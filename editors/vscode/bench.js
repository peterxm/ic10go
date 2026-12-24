// IC10 Go: in-game testbench integration.
//
// Talks to the `ic10go-testbench` mod (see tools/ingame-testbench) over
// NDJSON/TCP and surfaces it in the editor:
//
//   * a status-bar item showing the connection and selected chip,
//   * an "IC10 Testbench" view (activity bar) with registers, stack and devices,
//   * a beautiful "IC10 Chip State" webview panel,
//   * commands to upload/download the current .icg, refresh state, toggle live
//     updates, edit a device input and run a testbench scenario.
//
// Written in plain JavaScript with no npm dependencies (Node's built-in `net`),
// matching the rest of the extension.

'use strict';

const vscode = require('vscode');
const net = require('net');
const dgram = require('dgram');
const path = require('path');
const crypto = require('crypto');

// sourceFingerprint matches the mod's GameApi.Fingerprint: SHA1 of the source
// with CRLF normalised and trailing whitespace trimmed, first 4 bytes as hex.
// It lets the editor tell whether an open .icg compiles to exactly the program
// a chip is running.
function sourceFingerprint(code) {
    const norm = String(code || '').replace(/\r\n/g, '\n').replace(/\r/g, '\n').replace(/\s+$/, '');
    return crypto.createHash('sha1').update(norm, 'utf8').digest('hex').slice(0, 8);
}

function t(en, zh) {
    return (vscode.env.language || 'en').toLowerCase().startsWith('zh') ? zh : en;
}

// ALIAS_RE matches `alias NAME rN|sp|ra` (the register form). Device aliases
// name a port, not a value, so they are not watchable.
const ALIAS_RE = /^\s*alias\s+([A-Za-z_][A-Za-z0-9_]*)\s+(r(?:[0-9]|1[0-5])|sp|ra)\b/i;

// parseAliases extracts the register aliases of a raw IC10 program, in order and
// without duplicates.
function parseAliases(text) {
    const out = [];
    const seen = new Set();
    for (const raw of String(text || '').split('\n')) {
        const m = ALIAS_RE.exec(raw.replace(/[#;].*$/, ''));
        if (!m) continue;
        const name = m[1];
        const reg = m[2].toLowerCase();
        if (seen.has(name)) continue;
        seen.add(name);
        out.push({ name, reg });
    }
    return out;
}

// HASH_LOGIC names the device logic entries whose numeric value is a prefab
// hash (see the game's LogicType table), so they can be labelled with the
// prefab they refer to.
const HASH_LOGIC = /^(PrefabHash|NameHash|OccupantHash)$/;

// fmtStackValue renders a stack value as an IC10 numeric literal (integers with
// no decimal point), matching what a data loader writes.
function fmtStackValue(v) {
    const n = Number(v);
    if (!isFinite(n)) return '0';
    if (Number.isInteger(n)) return String(n);
    return String(Number(n.toPrecision(10)));
}

// programDataForChip builds the per-chip data block stored in programData after
// a push. For a multi-chip build the top-level data block carries access/layout
// (and mirrors chip 0's loader), so chip loader/loaders/setup must be taken
// from the chosen chip (or an optional per-chip `data` block) while keeping the
// shared access/layout and any per-chip start/end/sentinel fields.
function programDataForChip(out, chip) {
    const top = (out && out.data) || {};
    const own = (chip && chip.data) || {};
    const data = Object.assign({}, top, own);
    if (chip) {
        delete data.loader;
        delete data.loaders;
        delete data.setup;
        delete data.needed;
        const loader = own.loader !== undefined ? own.loader : chip.loader;
        const loaders = own.loaders !== undefined ? own.loaders : chip.loaders;
        const setup = own.setup !== undefined ? own.setup : chip.setup;
        const needed = own.needed !== undefined ? !!own.needed : !!(loader || (loaders && loaders.length));
        if (loader !== undefined) data.loader = loader;
        if (loaders !== undefined) data.loaders = loaders;
        if (setup !== undefined) data.setup = setup;
        data.needed = needed;
    }
    if (!data.access && top.access) data.access = top.access;
    if (!data.layout && top.layout) data.layout = top.layout;
    return data;
}

// ---------------------------------------------------------------------------
// NDJSON client
// ---------------------------------------------------------------------------

class BenchClient {
    constructor(socket) {
        this.socket = socket;
        this.buf = '';
        this.nextId = 1;
        this.pending = new Map();
        this.eventHandlers = [];
        this.closeHandlers = [];
        this.closed = false;
        socket.setEncoding('utf8');
        socket.on('data', (d) => this.onData(d));
        socket.on('error', () => this.shutdown());
        socket.on('close', () => this.shutdown());
        this.socket.setNoDelay(true);
    }

    static connect(host, port, timeoutMs) {
        return new Promise((resolve, reject) => {
            const socket = net.createConnection({ host, port });
            let settled = false;
            const timer = setTimeout(() => {
                if (settled) return;
                settled = true;
                socket.destroy();
                reject(new Error(t('connection timed out', '连接超时')));
            }, timeoutMs || 3000);
            socket.once('error', (err) => {
                if (settled) return;
                settled = true;
                clearTimeout(timer);
                socket.destroy();
                reject(err);
            });
            socket.once('connect', () => {
                if (settled) return;
                settled = true;
                clearTimeout(timer);
                resolve(new BenchClient(socket));
            });
        });
    }

    onData(chunk) {
        this.buf += chunk;
        let i;
        while ((i = this.buf.indexOf('\n')) >= 0) {
            const line = this.buf.slice(0, i);
            this.buf = this.buf.slice(i + 1);
            if (!line.trim()) continue;
            let msg;
            try {
                msg = JSON.parse(line);
            } catch (err) {
                continue;
            }
            this.dispatch(msg);
        }
    }

    dispatch(msg) {
        if (msg.id !== undefined && msg.id !== null && (msg.ok === true || msg.ok === false)) {
            const p = this.pending.get(msg.id);
            if (!p) return;
            this.pending.delete(msg.id);
            if (msg.ok) p.resolve(msg.result || {});
            else {
                const err = new Error((msg.error && msg.error.message) || 'error');
                err.code = msg.error && msg.error.code;
                p.reject(err);
            }
            return;
        }
        if (msg.event) {
            for (const h of this.eventHandlers) {
                try {
                    h(msg);
                } catch (err) {
                    // ignore a broken handler
                }
            }
        }
    }

    call(cmd, args) {
        const id = this.nextId++;
        return new Promise((resolve, reject) => {
            if (this.closed) {
                reject(new Error(t('not connected', '未连接')));
                return;
            }
            this.pending.set(id, { resolve, reject });
            this.socket.write(JSON.stringify({ id, cmd, args: args || {} }) + '\n');
            setTimeout(() => {
                if (this.pending.has(id)) {
                    this.pending.delete(id);
                    reject(new Error(cmd + ' ' + t('timed out', '超时')));
                }
            }, 60000);
        });
    }

    onEvent(h) {
        this.eventHandlers.push(h);
    }

    onClose(h) {
        this.closeHandlers.push(h);
    }

    shutdown() {
        if (this.closed) return;
        this.closed = true;
        for (const p of this.pending.values()) p.reject(new Error(t('connection closed', '连接已关闭')));
        this.pending.clear();
        for (const h of this.closeHandlers) {
            try {
                h();
            } catch (err) {
                // ignore
            }
        }
    }

    close() {
        this.closed = true;
        try {
            this.socket.destroy();
        } catch (err) {
            // ignore
        }
    }
}

// ---------------------------------------------------------------------------
// Tree provider
// ---------------------------------------------------------------------------

class BenchTree {
    constructor(bench) {
        this.bench = bench;
        this.emitter = new vscode.EventEmitter();
        this.onDidChangeTreeData = this.emitter.event;
    }

    refresh() {
        this.emitter.fire();
    }

    getTreeItem(el) {
        return el;
    }

    getChildren(el) {
        try {
            if (!el) return this.roots();
            switch (el._kind) {
                case 'registers':
                    return this.registerItems();
                case 'variables':
                    return this.variableItems();
                case 'stack':
                    return this.stackItems();
                case 'devices':
                    return this.deviceItems();
                case 'chip':
                    return this.chipItems();
                case 'chipGroup':
                    return this.chipGroupItems(el);
                case 'serverList':
                    return this.serverListItems();
                case 'chipLeaf':
                    return [];
                default:
                    return [];
            }
        } catch (err) {
            const out = this.bench && this.bench.client && this.bench.client.output;
            if (out) out.appendLine('IC10 tree: ' + (err && err.message));
            return [];
        }
    }

    roots() {
        const b = this.bench;
        const items = [];
        const conn = new vscode.TreeItem(
            b.conn
                ? t(`Connected · ${b.cfg().host}:${b.cfg().port}`, `已连接 · ${b.cfg().host}:${b.cfg().port}`)
                : t('Connect to game…', '连接到游戏…'),
            vscode.TreeItemCollapsibleState.None
        );
        conn.iconPath = new vscode.ThemeIcon(
            b.conn ? 'plug' : 'debug-disconnect',
            b.conn ? new vscode.ThemeColor('testing.iconPassed') : undefined
        );
        // TreeItem.command must be a Command object, not a bare string: VSCode
        // reads .command off it, so a string yields "command 'undefined'".
        conn.command = b.conn
            ? { command: 'icg.bench.connectionMenu', title: t('Reconnect', '重新连接') }
            : { command: 'icg.bench.connect', title: t('Connect', '连接') };
        conn.contextValue = 'connection';
        items.push(conn);

        // The current network session: for a client, the server it is connected
        // to (address:port, or a Steam id when reached over P2P). Click to copy.
        const sv = b.server;
        if (sv) {
            const isHost = sv.role === 'server';
            const host = sv.address || (isHost ? sv.localIp : '');
            const full = host && sv.port ? `${host}:${sv.port}` : host;
            const peer = [sv.hostSteamId, sv.hostId].find((v) => v && v !== '0' && v !== '-1') || '';
            const geo = b.geo;
            const flag = geo && geo.emoji ? geo.emoji + ' ' : '';
            let label = '';
            if (full) {
                label = isHost ? t(`Local host: ${full}`, `本地主机：${full}`) : t(`Server: ${full}`, `服务器：${full}`);
            } else if (peer) {
                label = t(`Server (Steam): ${peer}`, `服务器（Steam）：${peer}`);
            } else if (sv.name) {
                label = t(`Server: ${sv.name}`, `服务器：${sv.name}`);
            }
            if (label) {
                const item = new vscode.TreeItem(flag + label, vscode.TreeItemCollapsibleState.None);
                item.iconPath = new vscode.ThemeIcon('globe');
                const bits = [];
                if (sv.name && sv.name !== host) bits.push(sv.name);
                if (geo && geo.country) bits.push(geo.emoji ? `${geo.emoji} ${geo.country}` : geo.country);
                if (sv.map) bits.push(sv.map);
                if (isHost) bits.push(t('host', '主机'));
                if (sv.players != null || sv.maxPlayers) bits.push(`${sv.players || 0}/${sv.maxPlayers || 0}`);
                item.description = bits.join(' · ');
                item.tooltip = [
                    sv.name && t(`name: ${sv.name}`, `名称：${sv.name}`),
                    full && t(`address: ${full}`, `地址：${full}`),
                    geo && geo.country && t(`region: ${geo.country}${geo.region ? ' · ' + geo.region : ''}`,
                        `地区：${geo.country}${geo.region ? ' · ' + geo.region : ''}`),
                    sv.latency > 0 && t(`latency: ${sv.latency} ms`, `延迟：${sv.latency} ms`),
                    sv.players != null || sv.maxPlayers
                        ? t(`players: ${sv.players || 0}/${sv.maxPlayers || 0}`, `在线：${sv.players || 0}/${sv.maxPlayers || 0}`)
                        : '',
                    sv.version && t(`version: ${sv.version}`, `版本：${sv.version}`),
                    sv.map && t(`map: ${sv.map}`, `地图：${sv.map}`),
                    sv.uptime > 0 && t(`uptime: ${Math.floor(sv.uptime / 3600)}h`, `已运行：${Math.floor(sv.uptime / 3600)}h`),
                    sv.steamId && sv.steamId !== '0' && `steamId: ${sv.steamId}`,
                    peer && `host: ${peer}`,
                    sv.role && t(`role: ${sv.role}`, `角色：${sv.role}`),
                    (full || peer) && t('click to copy', '点击复制'),
                ].filter(Boolean).join('\n');
                item.contextValue = 'server';
                item.command = { command: 'icg.bench.copyServer', title: t('Copy address', '复制地址') };
                items.push(item);
            }
        }

        // The server-browser list (expand to see address/players/ping/flag).
        const sl = b.serverList || [];
        if (sl.length) {
            const sortLabel = {
                name: t('name', '名称'),
                players: t('players', '人数'),
                latency: t('latency', '延迟'),
                country: t('country', '国别'),
                password: t('no password first', '无密码优先'),
                address: t('IP', 'IP'),
            }[b.serverSort || 'name'] || 'name';
            const pinging = b.pinging ? ` · ping ${b.pinging.done}/${b.pinging.total}` : '';
            const node = new vscode.TreeItem(
                t(`Server list (${sl.length} · by ${sortLabel}${pinging})`, `服务器列表（${sl.length} · 按${sortLabel}${pinging}）`),
                vscode.TreeItemCollapsibleState.Collapsed
            );
            node.iconPath = new vscode.ThemeIcon('list-unordered');
            node.contextValue = 'serverList';
            node._kind = 'serverList';
            node.tooltip = t('Click the title-bar sort icon to change the order', '点标题栏的排序图标可改排序');
            items.push(node);
        }

        const chips = b.chips || [];
        const sel = b.state && b.state.chip;
        if (b.noChip) {
            // Connected, but no usable programmable chip (an empty world, or
            // hosts without a chip inserted): a normal state, not an error.
            const none = new vscode.TreeItem(
                t('no programmable chip in this world', '当前世界没有可编程芯片'),
                vscode.TreeItemCollapsibleState.None
            );
            none.iconPath = new vscode.ThemeIcon('info');
            none.tooltip = t(
                'Place an IC10 chip, or load a save that has one, then refresh.',
                '放一个 IC10 芯片，或载入带芯片的存档，然后刷新。'
            );
            items.push(none);
        } else if (chips.length) {
            // Group hosts: with code, with a chip but no code, and no chip at
            // all. Each sorted by name descending. The last two are collapsed by
            // default (there are usually many of them).
            const withCode = chips.filter((c) => c.programmable !== false && c.lines > 0);
            const noCode = chips.filter((c) => c.programmable !== false && !c.lines);
            const noChip = chips.filter((c) => c.programmable === false);
            const groups = [
                { label: t('Chip · code', '有芯片 · 有代码'), list: withCode, open: true, icon: 'circuit-board' },
                { label: t('Chip · no code', '有芯片 · 无代码'), list: noCode, open: false, icon: 'warning' },
                { label: t('No chip', '无芯片'), list: noChip, open: false, icon: 'circle-slash' },
            ];
            for (const g of groups) {
                if (!g.list.length) continue;
                g.list.sort(chipByNameDesc);
                const item = new vscode.TreeItem(
                    `${g.label} (${g.list.length})`,
                    g.open ? vscode.TreeItemCollapsibleState.Expanded : vscode.TreeItemCollapsibleState.Collapsed
                );
                item._kind = 'chipGroup';
                item._chips = g.list;
                item.contextValue = 'chipGroup';
                item.iconPath = new vscode.ThemeIcon(g.icon);
                items.push(item);
            }
        } else if (sel) {
            items.push(chipNode(sel, true));
        }
        return items;
    }

    chipGroupItems(el) {
        const sel = this.bench.state && this.bench.state.chip;
        return (el._chips || []).map((chip) => chipNode(chip, sameChip(chip, sel)));
    }

    // serverListItems renders the server-browser list, one row per server.
    serverListItems() {
        const b = this.bench;
        const list = sortServers(b.serverList || [], b.serverSort || 'name', b.geoCache, b.pingCache);
        const missing = [];
        const ping = (s) => {
            const c = b.pingCache && b.pingCache.get(`${s.address}:${s.port}`);
            return c && c.rtt != null ? c.rtt : 0;
        };
        const items = list.map((s) => {
            const rtt = ping(s);
            const host = s.address && s.port ? `${s.address}:${s.port}` : s.address || '';
            const geo = b.geoCache && b.geoCache.get(s.address);
            const flag = geo && geo.emoji ? geo.emoji + ' ' : '';
            const lock = s.password ? '🔒 ' : '';
            const item = new vscode.TreeItem(
                `${flag}${lock}${s.name || host}`,
                vscode.TreeItemCollapsibleState.None
            );
            item.iconPath = new vscode.ThemeIcon('server');
            const bits = [];
            if (host) bits.push(host);
            if (geo && geo.country) bits.push(geo.emoji ? `${geo.emoji} ${geo.country}` : geo.country);
            if (s.players != null || s.maxPlayers) bits.push(`${s.players || 0}/${s.maxPlayers || 0}`);
            if (rtt > 0) bits.push(`${rtt}ms`);
            item.description = bits.join(' · ');
            item.tooltip = [
                s.name && t(`name: ${s.name}`, `名称：${s.name}`),
                host && t(`address: ${host}`, `地址：${host}`),
                geo && geo.country && t(`region: ${geo.country}${geo.region ? ' · ' + geo.region : ''}`,
                    `地区：${geo.country}${geo.region ? ' · ' + geo.region : ''}`),
                rtt > 0 && t(`latency: ${rtt} ms`, `延迟：${rtt} ms`),
                s.players != null || s.maxPlayers
                    ? t(`players: ${s.players || 0}/${s.maxPlayers || 0}`, `在线：${s.players || 0}/${s.maxPlayers || 0}`)
                    : '',
                s.map && t(`map: ${s.map}`, `地图：${s.map}`),
                s.version && t(`version: ${s.version}`, `版本：${s.version}`),
                s.uptime > 0 && t(`uptime: ${Math.floor(s.uptime / 3600)}h`, `已运行：${Math.floor(s.uptime / 3600)}h`),
                host && t('click to copy address', '点击复制地址'),
            ].filter(Boolean).join('\n');
            item.contextValue = 'serverListRow';
            item.command = { command: 'icg.bench.copyAddress', title: t('Copy address', '复制地址'), arguments: [host] };
            if (host && s.address && b.geoCache && !b.geoCache.has(s.address)) missing.push(s.address);
            return item;
        });
        if (missing.length) b.lookupGeos(missing);
        // Ping any entries we do not have a fresh RTT for (cached 2 min).
        if (
            !b.pinging &&
            (b.serverList || []).some(
                (s) => s.address && s.port && !(b.pingCache && b.pingCache.has(`${s.address}:${s.port}`))
            )
        ) {
            b.pingAll(false);
        }
        return items;
    }

    chipItems() {
        const st = this.bench.state || {};
        const out = [];
        if (this.bench.watchVars().length) out.push(group('variables', t('Variables', '变量'), 'symbol-variable'));
        if (st.registers) out.push(group('registers', t('Registers', '寄存器'), 'symbol-number'));
        if (st.stack) out.push(group('stack', t('Stack', '栈'), 'database'));
        if (st.devices && st.devices.length) out.push(group('devices', t('Devices', '设备'), 'server-process'));
        return out;
    }

    // variableItems lists the .icg variables live at the chip's current source
    // line, each showing the value of the register that holds it (the mapping
    // comes from the compiler's watch table, since IC10 reuses registers).
    variableItems() {
        const out = [];
        for (const v of this.bench.watchVars()) {
            const item = new vscode.TreeItem(v.name, vscode.TreeItemCollapsibleState.None);
            item.description = String(v.value);
            item.tooltip = `${v.name} = ${v.value}  [${v.reg}${v.type ? ' · ' + v.type : ''}]`;
            item.iconPath = new vscode.ThemeIcon('symbol-variable');
            // Clicking a watched variable changes it in place (the mod's
            // `setreg`): the fastest way to steer a paused chip by hand.
            if (v.reg) {
                item.tooltip += '\n' + t('click to change the value', '点击修改该值');
                item.command = { command: 'icg.bench.setValue', title: t('Change value', '修改值'), arguments: [{ reg: v.reg, value: v.value, name: v.name }] };
            }
            out.push(item);
        }
        return out;
    }

    registerItems() {
        const r = (this.bench.state && this.bench.state.registers) || {};
        const order = ['r0', 'r1', 'r2', 'r3', 'r4', 'r5', 'r6', 'r7', 'r8', 'r9', 'r10', 'r11', 'r12', 'r13', 'r14', 'r15', 'ra', 'sp'];
        const out = [];
        for (const k of order) {
            if (!(k in r)) continue;
            const item = new vscode.TreeItem(k, vscode.TreeItemCollapsibleState.None);
            item.description = String(r[k]);
            item.iconPath = new vscode.ThemeIcon(k === 'sp' ? 'arrow-both' : k === 'ra' ? 'reply' : 'symbol-number');
            if (k === 'sp' || k === 'ra') item.iconPath = new vscode.ThemeIcon('symbol-constant', new vscode.ThemeColor('charts.orange'));
            item.tooltip = `${k} = ${r[k]}\n` + t('click to change the value', '点击修改该值');
            item.command = { command: 'icg.bench.setValue', title: t('Change value', '修改值'), arguments: [{ reg: k, value: r[k] }] };
            out.push(item);
        }
        return out;
    }

    stackItems() {
        const s = (this.bench.state && this.bench.state.stack) || { sp: 0, values: {} };
        const vals = s.values || {};
        const sp = s.sp || 0;
        const keys = Object.keys(vals).map(Number).sort((a, b) => a - b);
        const out = [];
        for (const i of keys) {
            if (i > sp && vals[String(i)] === 0) continue; // hide empty slots above sp
            const item = new vscode.TreeItem(`[${i}]`, vscode.TreeItemCollapsibleState.None);
            item.description = String(vals[String(i)]);
            if (i === sp) {
                item.iconPath = new vscode.ThemeIcon('arrow-right', new vscode.ThemeColor('charts.orange'));
                item.tooltip = t('stack pointer', '栈指针');
            } else {
                item.iconPath = new vscode.ThemeIcon('blank');
            }
            item.tooltip = (item.tooltip ? item.tooltip + '\n' : '') + t('click to change the value', '点击修改该值');
            item.command = { command: 'icg.bench.setValue', title: t('Change value', '修改值'), arguments: [{ stack: i, value: vals[String(i)] }] };
            out.push(item);
            if (out.length >= 128) {
                const more = new vscode.TreeItem(t('… more in the panel', '…更多见面板'), vscode.TreeItemCollapsibleState.None);
                more.iconPath = new vscode.ThemeIcon('ellipsis');
                out.push(more);
                break;
            }
        }
        return out;
    }

    deviceItems() {
        const devices = (this.bench.state && this.bench.state.devices) || [];
        const out = [];
        for (const d of devices) {
            const present = d.present !== false;
            const item = new vscode.TreeItem(
                d.port,
                present ? vscode.TreeItemCollapsibleState.Collapsed : vscode.TreeItemCollapsibleState.None
            );
            item._kind = present ? 'device' : 'deviceEmpty';
            item.description = [d.binding, present ? d.name || d.prefab : t('empty', '空')]
                .filter(Boolean)
                .join(' · ');
            item.iconPath = new vscode.ThemeIcon(
                'server-process',
                present ? undefined : new vscode.ThemeColor('disabledForeground')
            );
            item._logic = present ? d.logic || {} : {};
            // Trackable from the context menu (same as a host); the panel has its
            // own button. Present but id-less (an older mod) simply has no entry.
            item.contextValue = present ? 'device' : 'deviceEmpty';
            item._id = d.id;
            item._label = d.name || d.prefab || d.port;
            out.push(item);
        }
        return out;
    }
}

function group(kind, label, icon) {
    const item = new vscode.TreeItem(label, vscode.TreeItemCollapsibleState.Collapsed);
    item._kind = kind;
    item.iconPath = new vscode.ThemeIcon(icon);
    return item;
}

function sameChip(a, b) {
    if (!a || !b) return false;
    if (a.id && b.id) return a.id === b.id;
    return (a.name || a.prefab) === (b.name || b.prefab);
}

// chipByNameDesc sorts chips by name (falling back to prefab) descending.
function chipByNameDesc(a, b) {
    const an = String(a.name || a.prefab || '');
    const bn = String(b.name || b.prefab || '');
    return bn.localeCompare(an, 'zh');
}

// flagEmoji turns a 2-letter country code into its regional-indicator flag.
function flagEmoji(cc) {
    if (!cc || cc.length !== 2) return '';
    return String.fromCodePoint(...[...cc.toUpperCase()].map((c) => 0x1f1e6 + c.charCodeAt(0) - 65));
}

// fetchGeo resolves an IP to {code, country, region, emoji} via ipwho.is, or
// undefined when it fails / is offline.
async function fetchGeo(ip) {
    try {
        const res = await fetch(`https://ipwho.is/${encodeURIComponent(ip)}`);
        const j = await res.json();
        if (!j || j.success === false || !j.country_code) return undefined;
        return {
            code: j.country_code,
            country: j.country || '',
            region: j.region || '',
            emoji: (j.flag && j.flag.emoji) || flagEmoji(j.country_code),
        };
    } catch (err) {
        return undefined;
    }
}

// sortServers returns a sorted copy of the server list. mode: name | players |
// latency | country | password | address.
function sortServers(list, mode, geoCache, pingCache) {
    const byName = (a, b) => (a.name || '').localeCompare(b.name || '', undefined, { sensitivity: 'base' });
    const geo = (s) => (geoCache && geoCache.get(s.address)) || null;
    const ping = (s) => {
        const c = pingCache && pingCache.get(`${s.address}:${s.port}`);
        return c && c.rtt != null ? c.rtt : 0;
    };
    const arr = list.slice();
    switch (mode) {
        case 'players':
            arr.sort((a, b) => (b.players || 0) - (a.players || 0) || byName(a, b));
            break;
        case 'latency':
            arr.sort((a, b) => {
                const la = ping(a) > 0 ? ping(a) : 1e9;
                const lb = ping(b) > 0 ? ping(b) : 1e9;
                return la - lb || byName(a, b);
            });
            break;
        case 'country':
            arr.sort((a, b) => {
                const ca = (geo(a) && geo(a).country) || '\uffff';
                const cb = (geo(b) && geo(b).country) || '\uffff';
                return ca.localeCompare(cb) || byName(a, b);
            });
            break;
        case 'password':
            arr.sort((a, b) => (a.password ? 1 : 0) - (b.password ? 1 : 0) || byName(a, b));
            break;
        case 'address':
            arr.sort((a, b) => (a.address || '').localeCompare(b.address || '') || byName(a, b));
            break;
        default:
            arr.sort(byName);
    }
    return arr;
}

// The RakNet offline-message magic, required for a server to answer an
// unconnected ping (ID_UNCONNECTED_PING 0x01 -> ID_UNCONNECTED_PONG 0x1c).
const RAKNET_MAGIC = Buffer.from([
    0x00, 0xff, 0xff, 0x00, 0xfe, 0xfe, 0xfe, 0xfe, 0xfd, 0xfd, 0xfd, 0xfd, 0x12, 0x34, 0x56, 0x78,
]);

// raknetPing resolves the round-trip time to a Stationeers server in ms, or
// null if it does not answer within timeoutMs.
function raknetPing(host, port, timeoutMs) {
    return new Promise((resolve) => {
        let done = false;
        const sock = dgram.createSocket('udp4');
        const pkt = Buffer.alloc(1 + 8 + 16 + 8);
        pkt[0] = 0x01;
        pkt.writeBigUInt64BE(BigInt(Date.now()), 1);
        RAKNET_MAGIC.copy(pkt, 9);
        pkt.writeBigUInt64BE(0n, 25);
        const start = Date.now();
        const finish = (v) => {
            if (done) return;
            done = true;
            clearTimeout(timer);
            try { sock.close(); } catch (err) { /* ignore */ }
            resolve(v);
        };
        const timer = setTimeout(() => finish(null), timeoutMs);
        sock.on('message', (msg) => {
            if (msg.length && msg[0] === 0x1c) finish(Date.now() - start);
        });
        sock.on('error', () => finish(null));
        try {
            sock.send(pkt, 0, pkt.length, port, host, (err) => { if (err) finish(null); });
        } catch (err) {
            finish(null);
        }
    });
}

// isNoChip reports whether an error means the selected holder has no chip (or
// the world has no programmable chip), which the UI treats as a normal state.
function isNoChip(err) {
    const msg = (err && (err.message || err.code)) || '';
    return /no-chip|no chip|not a ProgrammableChip/i.test(msg);
}

// posPick builds a QuickPick item for a host found by position (locate --at).
function posPick(hit, prefix, tag) {
    const chip = hit.chip || hit;
    const name = chip.name || chip.prefab || `chip#${chip.index}`;
    let extra = '';
    if (chip.programmable === false) extra = ` · ${t('no chip', '无芯片')}`;
    else if (!chip.lines) extra = ` · ${t('no code', '无代码')}`;
    else extra = ` · ${chip.lines} ${t('lines', '行')}`;
    return {
        label: `${prefix}  ${name}`,
        description: [tag, chip.prefab].filter(Boolean).join(' · ') + extra,
        chip,
    };
}

// chipNode renders one host/chip in the tree. The selected chip expands into
// Registers / Stack / Devices; others are clickable to select.
function chipNode(chip, selected) {
    const name = chip.name || chip.prefab || `chip#${chip.index}`;
    const item = new vscode.TreeItem(
        name,
        selected ? vscode.TreeItemCollapsibleState.Expanded : vscode.TreeItemCollapsibleState.None
    );
    item._kind = selected ? 'chip' : 'chipLeaf';
    item._chip = chip;
    item.contextValue = 'chip';
    item.iconPath = new vscode.ThemeIcon(
        'circuit-board',
        selected ? new vscode.ThemeColor('charts.blue') : undefined
    );
    const tags = [];
    if (chip.programmable === false) tags.push(t('no chip', '无芯片'));
    else if (!chip.lines) tags.push(t('no code', '无代码'));
    if (chip.powered === false) tags.push(t('no power', '未通电'));
    if (chip.lines) tags.push(`${chip.lines} ${t('lines', '行')}`);
    item.description = tags.join(' · ');
    let tip = `**${name}**\n\n`;
    if (chip.prefab) tip += `\`${chip.prefab}\`\n\n`;
    if (chip.chipPrefab) tip += t('chip: ', '芯片：') + `\`${chip.chipPrefab}\`\n\n`;
    if (chip.programmable !== false && !chip.lines) {
        tip += t('no program on this chip', '这块 host 的芯片没有程序') + '\n\n';
    }
    if (chip.powered === false) tip += t('not powered', '未通电') + '\n\n';
    if (chip.pos) {
        const { x, y, z, yaw } = chip.pos;
        const yawPart = yaw ? ` · yaw ${Math.round(yaw)}°` : '';
        tip += t('at ', '位置：') + `(${x.toFixed(1)}, ${y.toFixed(1)}, ${z.toFixed(1)})${yawPart}\n\n`;
    }
    if (chip.fp) tip += `fp \`${chip.fp}\`\n\n`;
    item.tooltip = new vscode.MarkdownString(tip);
    if (!selected && chip.programmable !== false) {
        item.command = {
            command: 'icg.bench.selectChip',
            title: t('Select', '选择'),
            arguments: [chip],
        };
    }
    return item;
}

// getChildren for a device node needs its logic map; BenchTree.getChildren
// handles the standard kinds above, so extend it here for 'device'.
const baseGetChildren = BenchTree.prototype.getChildren;
BenchTree.prototype.getChildren = function (el) {
    try {
        if (el && el._kind === 'device') {
            const out = [];
            for (const k of Object.keys(el._logic || {})) {
                const item = new vscode.TreeItem(k, vscode.TreeItemCollapsibleState.None);
                const label = this.bench.prefabLabel(k, el._logic[k]);
                item.description = label ? `${el._logic[k]} · ${label}` : String(el._logic[k]);
                item.iconPath = new vscode.ThemeIcon('symbol-field');
                item.contextValue = 'deviceLogic';
                item.command = {
                    command: 'icg.bench.setDevice',
                    title: 'Set value',
                    arguments: [{ port: el.label, logic: k, value: el._logic[k] }],
                };
                out.push(item);
            }
            return out;
        }
        return baseGetChildren.call(this, el);
    } catch (err) {
        return [];
    }
};

// ---------------------------------------------------------------------------
// Main integration
// ---------------------------------------------------------------------------

class Bench {
    constructor(client) {
        this.client = client; // LspClient: execCli / buildFlags / withTempFile / output / activeICG
        this.conn = undefined;
        this.state = undefined;
        this.chips = [];
        this.sel = undefined; // chip selector pinned for state/set
        this.nearOnly = false; // show only hosts within ±4 of the player
        this.playerPos = undefined;
        this.watching = false;
        this.tree = undefined;
        this.panel = undefined;
        this.report = undefined;
        this.status = undefined;
        this.prefabs = undefined; // hash -> {name,title}, from the language server
        this.prefabsLoading = false;
        this.programMap = undefined; // {uri, map: IC10 line -> .icg line} of the last push
        this.runDecor = undefined;
        this.portsPanel = undefined;
        this.writesPanel = undefined;
        this.comparePanel = undefined;
        this.compareTimer = undefined;
        this.compareLive = false;
        this.writesBaseline = undefined; // key -> value captured with "Set baseline"
        this.lastWrites = [];
        this.store = undefined; // context.workspaceState
        this.restoreWatch = false;
        this.programData = undefined; // out.data from the last push (range/access)
    }

    // chipSel builds the protocol chip selector for the given chip.
    chipSel(chip) {
        if (!chip) return undefined;
        return chip.id ? { id: chip.id } : { index: chip.index };
    }

    // ensurePrefabs loads the prefab hash -> name table from the language
    // server once, then refreshes the tree and panel so hash-valued logic
    // (PrefabHash/NameHash/OccupantHash) shows the prefab it refers to.
    ensurePrefabs() {
        if (this.prefabs || this.prefabsLoading) return;
        this.prefabsLoading = true;
        this.client
            .request('ic10/prefabs', {})
            .then((r) => {
                this.prefabs = (r && r.prefabs) || {};
            })
            .catch(() => {
                // Older ic10c without ic10/prefabs: stop retrying (labeling off).
                this.prefabs = {};
            })
            .then(() => {
                this.prefabsLoading = false;
                if (this.tree) this.tree.refresh();
                this.renderPanel();
            });
    }

    // prefabLabel resolves a device logic value to a prefab name when the logic
    // key names a prefab hash. Returns '' when unknown or not a hash value.
    prefabLabel(logic, value) {
        if (!this.prefabs || !HASH_LOGIC.test(logic)) return '';
        const v = Number(value);
        if (!isFinite(v)) return '';
        const e = this.prefabs[(v >>> 0).toString()];
        return (e && e.name) || '';
    }

    // updateRunLine highlights the source line the chip is executing and
    // refreshes the per-line CodeLens step controls, which follow the PC.
    updateRunLine() {
        if (this.runDecor) {
            const editors = vscode.window.visibleTextEditors || [];
            for (const ed of editors) ed.setDecorations(this.runDecor, []);
            const ed = this.runTargetEditor(editors);
            if (ed) {
                const at = this.runLine(ed.document);
                if (at != null) {
                    const line = Math.min(Math.max(0, at), Math.max(0, ed.document.lineCount - 1));
                    ed.setDecorations(this.runDecor, [new vscode.Range(line, 0, line, 0)]);
                }
            }
        }
        if (this.codeLensEmitter) this.codeLensEmitter.fire();
    }

    // runTargetEditor picks the visible editor to mark: the uploaded/pulled
    // program's editor when visible, else the active raw-IC10 editor.
    runTargetEditor(editors) {
        const list = editors || vscode.window.visibleTextEditors || [];
        if (this.programMap) {
            const prog = list.find((e) => e.document.uri.toString() === this.programMap.uri);
            if (prog) return prog;
        }
        const act = vscode.window.activeTextEditor;
        if (act && act.document.languageId === 'ic10') return act;
        return undefined;
    }

    // runLine maps the chip's current PC to a 0-based line of `doc`, or null.
    //
    // chip.LineNumber is 0-based (the compiler emits `j 0` to loop to the first
    // line), while the line map is indexed by the 1-based IC10 line, so add 1.
    // A raw IC10 document (language ic10) needs no recorded map: its line numbers
    // are its own, so an identity map keeps the highlight after a reload/re-open
    // (untitled documents get a new URI).
    runLine(doc) {
        if (!doc || this.state == null) return null;
        const l0 = Number(this.state.line);
        if (!isFinite(l0) || l0 < 0) return null;
        if (this.programMap && doc.uri.toString() === this.programMap.uri) {
            const src = this.programMap.map && this.programMap.map[l0 + 1];
            return src ? src - 1 : null;
        }
        if (doc.languageId === 'ic10') {
            return Math.min(l0, Math.max(0, doc.lineCount - 1));
        }
        return null;
    }

    // runtimeLine is runLine's inverse: the 0-based IC10 line the chip should
    // stop at for a 1-based source line — the first IC10 line mapped to it, or
    // the first one after it (so a comment or a blank line still runs to the
    // next statement). Null when the document has no recorded map; raw IC10
    // documents use their own line numbers.
    runtimeLine(doc, srcLine) {
        if (!doc) return null;
        const pm = this.programMap;
        if (pm && doc.uri.toString() === pm.uri && Array.isArray(pm.map)) {
            let after = null;
            for (let ic = 1; ic < pm.map.length; ic++) {
                const s = pm.map[ic];
                if (!s) continue;
                if (s === srcLine) return ic - 1;
                if (s > srcLine && after == null) after = ic - 1;
            }
            return after;
        }
        if (doc.languageId === 'ic10') return Math.min(srcLine - 1, Math.max(0, doc.lineCount - 1));
        return null;
    }

    // setProgramMap records the line map of the program that was just uploaded /
    // pulled. A saved .icg keeps a stable URI, so its map is persisted and
    // restored after a reload (an untitled document gets a new URI, where the
    // raw-IC10 identity fallback in runLine takes over instead).
    setProgramMap(doc, map, vars) {
        const uri = doc.uri.toString();
        this.programMap = { uri, map, vars };
        try {
            if (this.store && doc.uri.scheme === 'file') this.store.update('icg.bench.map', { uri, map, vars });
        } catch (err) {
            // ignore an unserialisable map
        }
    }

    // hydrateWatch fills the watch table (and the line map) for an open .icg
    // that compiles to exactly the program the chip is running, so the watch
    // window works even when the program was uploaded before this feature
    // existed or the recording was restored from an older session. It recompiles
    // the document with the same flags as push and only records the result when
    // the fingerprint matches the chip's source. Runs once per (uri, fp).
    async hydrateWatch() {
        const st = this.state;
        const fp = st && st.chip && st.chip.fp;
        const editor = vscode.window.activeTextEditor;
        if (!fp || !editor || editor.document.languageId !== 'icg') return;
        const doc = editor.document;
        const uri = doc.uri.toString();
        const pm = this.programMap;
        if (pm && pm.uri === uri && pm.vars && pm.vars.length) return; // already recorded
        const key = uri + ':' + fp;
        if (this.watchHydratedKey === key) return;
        this.watchHydratedKey = key;
        try {
            await this.client.withTempFile(doc, async (tmp) => {
                const args = ['build', '--json', ...this.client.buildFlags(this.client.config()), tmp];
                const res = await this.client.execCli(args);
                let out;
                try {
                    out = JSON.parse(res.stdout);
                } catch (err) {
                    return;
                }
                if (!out.ok) return;
                // A multi-chip source needs the user to pick a block (push does).
                if (Array.isArray(out.chips) && out.chips.length > 1) return;
                if (!Array.isArray(out.vars) || !out.vars.length || !Array.isArray(out.lineMap)) return;
                if (sourceFingerprint(out.code) !== fp) {
                    this.client.output.appendLine(
                        `IC10 bench watch: ${path.basename(doc.fileName)} (${sourceFingerprint(out.code)}) is not the program on the chip (${fp}); upload it to enable the watch table.`
                    );
                    return;
                }
                this.setProgramMap(doc, out.lineMap, out.vars);
                this.updateRunLine();
                this.renderPanel();
                if (this.tree) this.tree.refresh();
            });
        } catch (err) {
            this.watchHydratedKey = undefined; // let a later refresh retry
        }
    }

    // watchVars lists the .icg variables live at the chip's current source line,
    // with the value of the register currently holding each one. It needs the
    // watch table recorded by the last push of a .icg (raw IC10 and pulled
    // programs have none).
    watchVars() {
        const st = this.state;
        if (!st) return [];
        const pm = this.programMap;
        if (pm && pm.vars && pm.vars.length && pm.map) {
            const l0 = Number(st.line);
            if (isFinite(l0) && l0 >= 0) {
                const line = pm.map[l0 + 1] || 0;
                const regs = st.registers || {};
                const out = [];
                if (line) {
                    for (const v of pm.vars) {
                        if (v.line !== line) continue;
                        const rk = 'r' + v.reg;
                        out.push({ name: v.name, value: regs[rk], reg: rk, type: v.type || '' });
                    }
                }
                if (out.length) return out;
            }
        }
        // Raw IC10 has no source variables; its only names are `alias`es.
        return this.aliasVars();
    }

    // watchDoc is the document the watch/run-line refer to: the uploaded/pulled
    // program when it is open, else the active raw-IC10 editor.
    watchDoc() {
        const pm = this.programMap;
        if (pm) {
            const d = (vscode.workspace.textDocuments || []).find((x) => x.uri.toString() === pm.uri);
            if (d) return d;
        }
        const act = vscode.window.activeTextEditor;
        if (act && act.document.languageId === 'ic10') return act.document;
        return undefined;
    }

    // aliasVars parses `alias NAME rN` / `alias NAME sp|ra` from a raw IC10
    // program and returns those named registers with their values. Device
    // aliases (d0..d5, db) are ignored: they name a port, not a value. The
    // parse is cached per document version (the watch list is rebuilt on every
    // refresh).
    aliasVars() {
        const doc = this.watchDoc();
        if (!doc || doc.languageId !== 'ic10') return [];
        const key = doc.uri.toString() + ':' + doc.version;
        if (this.aliasCacheKey !== key) {
            this.aliasCacheKey = key;
            this.aliasCache = parseAliases(doc.getText());
        }
        const regs = (this.state && this.state.registers) || {};
        return (this.aliasCache || []).map((a) => ({ name: a.name, value: regs[a.reg], reg: a.reg, type: '' }));
    }

    clearProgramMap() {
        this.programMap = undefined;
        try {
            if (this.store) this.store.update('icg.bench.map', null);
        } catch (err) {
            // ignore
        }
    }

    // benchCodeLenses puts clickable step controls on the executing line of doc
    // (the uploaded/pulled program, or the active raw-IC10 editor).
    benchCodeLenses(doc) {
        if (!this.cfg().highlightLine) return [];
        const isProg = this.programMap && doc.uri.toString() === this.programMap.uri;
        const act = vscode.window.activeTextEditor;
        const isRawActive = doc.languageId === 'ic10' && act && act.document.uri.toString() === doc.uri.toString();
        if (!isProg && !isRawActive) return [];
        const at = this.runLine(doc);
        if (at == null || at >= doc.lineCount) return [];
        const range = new vscode.Range(at, 0, at, 0);
        const mk = (title, command) => new vscode.CodeLens(range, { title, command });
        const n = this.cfg().runTicks;
        return [
            mk(t('▶ step 1 instruction', '▶ 单步 1 指令'), 'icg.bench.stepIns'),
            mk(t('⏭ 1 tick', '⏭ 1 tick'), 'icg.bench.step'),
            mk(t(`▶▶ run ${n} ticks`, `▶▶ 运行 ${n} tick`), 'icg.bench.runTicks'),
        ];
    }

    // revealRunLine scrolls the highlighted line into view. Used after an
    // instruction step, where following the PC is the whole point.
    revealRunLine() {
        const ed = this.runTargetEditor(vscode.window.visibleTextEditors);
        if (!ed) return;
        const at = this.runLine(ed.document);
        if (at == null) return;
        const line = Math.min(Math.max(0, at), Math.max(0, ed.document.lineCount - 1));
        ed.revealRange(new vscode.Range(line, 0, line, 0), vscode.TextEditorRevealType.InCenterIfOutsideViewport);
    }

    cfg() {
        const c = vscode.workspace.getConfiguration('icg');
        return {
            host: c.get('bench.host') || '127.0.0.1',
            port: c.get('bench.port') || 7800,
            autoConnect: c.get('bench.autoConnect') !== false,
            refreshInterval: c.get('bench.refreshInterval') || 0,
            watchOnOpen: c.get('bench.watchOnOpen') === true,
            runTicks: c.get('bench.runTicks') || 10,
            highlightLine: c.get('bench.highlightLine') !== false,
        };
    }

    register(context) {
        this.status = vscode.window.createStatusBarItem(vscode.StatusBarAlignment.Left, 90);
        this.status.command = 'icg.bench.openPanel';
        context.subscriptions.push(this.status);
        this.setStatus(false);

        this.runDecor = vscode.window.createTextEditorDecorationType({
            isWholeLine: true,
            backgroundColor: new vscode.ThemeColor('editor.rangeHighlightBackground'),
            borderWidth: '0 0 0 3px',
            borderStyle: 'solid',
            borderColor: new vscode.ThemeColor('editorInfo.foreground'),
            overviewRulerColor: new vscode.ThemeColor('editorInfo.foreground'),
            overviewRulerLane: vscode.OverviewRulerLane.Left,
            gutterIconPath: vscode.Uri.file(context.asAbsolutePath('resources/run-line.svg')),
            gutterIconSize: 'contain',
        });
        context.subscriptions.push(this.runDecor);

        // A per-line CodeLens on the executing line, so stepping is available
        // right at the code (the controls follow the PC).
        this.codeLensEmitter = new vscode.EventEmitter();
        context.subscriptions.push(this.codeLensEmitter);
        context.subscriptions.push(
            vscode.languages.registerCodeLensProvider([{ language: 'icg' }, { language: 'ic10' }], {
                onDidChangeCodeLenses: this.codeLensEmitter.event,
                provideCodeLenses: (doc) => this.benchCodeLenses(doc),
            })
        );
        context.subscriptions.push(vscode.window.onDidChangeActiveTextEditor(() => {
            this.updateRunLine();
            this.hydrateWatch();
        }));

        // Restore the last selected chip and the live-update toggle, so a reload
        // comes back to the same chip.
        this.store = context.workspaceState;
        this.globalStore = context.globalState;
        this.serverSort = 'name';
        this.pingCache = new Map(); // "ip:port" -> {rtt, at} (transient)
        this.geoCache = new Map(); // ip -> {code,country,region,emoji}
        try {
            const saved = this.globalStore && this.globalStore.get('icg.bench.geo');
            if (saved && typeof saved === 'object') {
                for (const [ip, g] of Object.entries(saved)) {
                    if (ip && g && g.code) this.geoCache.set(ip, g);
                }
            }
        } catch (err) {
            // ignore a corrupt cache
        }
        if (this.store) {
            const sel = this.store.get('icg.bench.sel');
            if (sel && typeof sel === 'object') this.sel = sel;
            this.restoreWatch = this.store.get('icg.bench.watching') === true;
            const ss = this.store.get('icg.bench.serverSort');
            if (typeof ss === 'string' && ss) this.serverSort = ss;
            // Restore the last uploaded .icg's line map, so the run-line
            // highlight / step CodeLens survive a window reload.
            const pm = this.store.get('icg.bench.map');
            if (pm && typeof pm === 'object' && typeof pm.uri === 'string' && Array.isArray(pm.map)) {
                this.programMap = { uri: pm.uri, map: pm.map, vars: Array.isArray(pm.vars) ? pm.vars : undefined };
            }
        }

        this.tree = new BenchTree(this);
        context.subscriptions.push(
            vscode.window.registerTreeDataProvider('icg.bench', this.tree)
        );

        const cmd = (name, fn) => context.subscriptions.push(vscode.commands.registerCommand(name, fn));
        cmd('icg.bench.connect', () => this.connect(false));
        cmd('icg.bench.disconnect', () => this.disconnect());
        cmd('icg.bench.connectionMenu', () => this.connectionMenu());
        cmd('icg.bench.push', () => this.push());
        cmd('icg.bench.pushAndBreak', () => this.pushAndBreak());
        cmd('icg.bench.pull', () => this.pull());
        cmd('icg.bench.refresh', () => this.refresh(true));
        cmd('icg.bench.copyServer', () => this.copyServer());
        cmd('icg.bench.copyAddress', (text) => this.copyAddress(text));
        cmd('icg.bench.serverSort', () => this.pickServerSort());
        cmd('icg.bench.pingServers', () => this.pingAll(true));
        cmd('icg.bench.watch', () => this.toggleWatch());
        cmd('icg.bench.pause', () => this.togglePause());
        cmd('icg.bench.step', () => this.runTicks(1));
        cmd('icg.bench.stepIns', () => this.stepIns());
        cmd('icg.bench.runTicks', () => this.runTicks(this.cfg().runTicks));
        cmd('icg.bench.runToLine', () => this.runToLine());
        cmd('icg.bench.setValue', (target) => this.promptSetValue(target));
        cmd('icg.bench.reset', () => this.reset());
        cmd('icg.bench.ports', () => this.showPorts());
        cmd('icg.bench.devices', () => this.showDevices());
        cmd('icg.bench.queryIds', () => this.queryIds());
        cmd('icg.bench.writes', () => this.showWrites(false));
        cmd('icg.bench.compare', () => this.showCompare());
        cmd('icg.bench.exportStack', () => this.exportStack());
        cmd('icg.bench.loadSave', () => this.loadSave());
        cmd('icg.bench.runScenario', () => this.runScenario());
        cmd('icg.bench.openPanel', () => this.openPanel());
        cmd('icg.bench.actions', () => this.actionsMenu());
        cmd('icg.bench.selectChip', (chip) => this.selectChip(chip));
        cmd('icg.bench.track', (arg) => this.trackChip(arg));
        cmd('icg.bench.trackPlayer', () => this.trackPlayer());
        cmd('icg.bench.findAt', () => this.findByPos());
        cmd('icg.bench.filterNear', () => this.setNear(true));
        cmd('icg.bench.clearNear', () => this.setNear(false));
        vscode.commands.executeCommand('setContext', 'icg.bench.nearOnly', this.nearOnly);
        cmd('icg.bench.setDevice', (arg) => this.setDevice(arg));
        cmd('icg.bench.pulseDevice', (arg) => this.pulseDevice(arg));

        const it = this.cfg().refreshInterval;
        if (it > 0) {
            const timer = setInterval(() => this.refresh(false), it);
            context.subscriptions.push({ dispose: () => clearInterval(timer) });
        }

        context.subscriptions.push(
            vscode.workspace.onDidChangeConfiguration((e) => {
                if (e.affectsConfiguration && e.affectsConfiguration('icg.bench')) this.setStatus(!!this.conn);
            })
        );

        if (this.cfg().autoConnect) {
            this.connect(true).catch(() => {});
        }
    }

    dispose() {
        this.disconnect();
        if (this.panel) this.panel.dispose();
        if (this.report) this.report.dispose();
        if (this.portsPanel) this.portsPanel.dispose();
        if (this.writesPanel) this.writesPanel.dispose();
        this.stopCompare();
        if (this.comparePanel) this.comparePanel.dispose();
    }

    // -- connection -------------------------------------------------------

    async connect(quiet) {
        if (this.conn) {
            if (!quiet) await this.refresh(true);
            return this.conn;
        }
        const { host, port } = this.cfg();
        try {
            this.conn = await BenchClient.connect(host, port);
            this.conn.onEvent((ev) => this.onEvent(ev));
            this.conn.onClose(() => this.onClose());
            this.setStatus(true);
            if (!quiet) {
                vscode.window.setStatusBarMessage(
                    t(`IC10: connected to the game (${host}:${port})`, `IC10: 已连接游戏（${host}:${port}）`),
                    3000
                );
            }
            await this.refresh(false);
            if (this.restoreWatch) {
                this.restoreWatch = false;
                if (!this.watching) this.toggleWatch();
            }
            return this.conn;
        } catch (err) {
            this.conn = undefined;
            this.setStatus(false);
            if (!quiet) {
                const retry = t('Retry', '重试');
                const settings = t('Settings', '设置');
                const pick = await vscode.window.showErrorMessage(
                    t(
                        `IC10: could not connect to the game testbench at ${host}:${port}. Is Stationeers running with the ic10go-testbench mod enabled?`,
                        `IC10: 无法连接游戏测试台 ${host}:${port}。游戏是否在运行且启用了 ic10go-testbench mod？`
                    ),
                    retry,
                    settings
                );
                if (pick === retry) return this.connect(false);
                if (pick === settings) {
                    vscode.commands.executeCommand('workbench.action.openSettings', 'icg.bench');
                }
            }
            return undefined;
        }
    }

    disconnect() {
        if (this.conn) {
            this.conn.close();
            this.conn = undefined;
        }
        this.watching = false;
        this.state = undefined;
        this.sel = undefined;
        this.setStatus(false);
        if (this.tree) this.tree.refresh();
        this.renderPanel();
        this.updateRunLine();
    }

    onClose() {
        this.conn = undefined;
        this.watching = false;
        this.sel = undefined;
        this.setStatus(false);
        if (this.tree) this.tree.refresh();
        this.renderPanel();
        this.updateRunLine();
    }

    // actionsMenu is the single "more actions" entry for the view title bar:
    // a grouped QuickPick instead of two dozen title icons.
    async actionsMenu() {
        const connected = !!this.conn;
        const watching = !!this.watching;
        const paused = !!(this.state && this.state.paused);
        const SEP = (vscode.QuickPickItemKind && vscode.QuickPickItemKind.Separator) || -1;
        const items = [];
        const sep = (label) => items.push({ label, kind: SEP });
        const add = (icon, label, description, run) => items.push({
            label: `$(${icon}) ${label}`,
            description: description || '',
            run,
        });
        const exec = (cmd) => () => vscode.commands.executeCommand(cmd);

        sep(t('Connection', '连接'));
        if (connected) {
            add('plug', t('Reconnect', '重新连接'), `${this.cfg().host}:${this.cfg().port}`, () => this.reconnect());
            add('debug-disconnect', t('Disconnect', '断开连接'), '', () => this.disconnect());
        } else {
            add('plug', t('Connect to Game Testbench', '连接游戏测试台'), `${this.cfg().host}:${this.cfg().port}`, () => this.connect(false));
        }
        add('refresh', t('Refresh Chip State', '刷新芯片状态'), '', exec('icg.bench.refresh'));
        add('folder-opened', t('Load Save', '载入存档'), '', exec('icg.bench.loadSave'));

        sep(t('Upload / Program', '上传 / 程序'));
        add('cloud-upload', t('Upload to Game', '上传到游戏'), '', exec('icg.bench.push'));
        add('cloud-upload', t('Upload and Pause at First Line', '上传并暂停在第一行'), '', exec('icg.bench.pushAndBreak'));
        add('cloud-download', t('Download from Game', '从游戏下载'), '', exec('icg.bench.pull'));
        add('beaker', t('Run Testbench Scenario', '运行测试台场景'), '', exec('icg.bench.runScenario'));
        add('go-to-file', t('Run to Cursor', '运行到光标'), '', exec('icg.bench.runToLine'));

        sep(t('Execution', '执行'));
        add('pulse', watching ? t('Live Updates: On', '实时刷新：开') : t('Live Updates: Off', '实时刷新：关'), '', exec('icg.bench.watch'));
        add(paused ? 'debug-continue' : 'debug-pause', paused ? t('Resume Game', '继续游戏') : t('Pause Game', '暂停游戏'), '', exec('icg.bench.pause'));
        add('debug-step-over', t('Step One Tick', '单步一个 tick'), '', exec('icg.bench.step'));
        add('debug-step-into', t('Step One Instruction', '单步一条指令'), '', exec('icg.bench.stepIns'));
        add('debug-continue', t('Run Ticks', '运行 N tick'), `${this.cfg().runTicks} ticks`, exec('icg.bench.runTicks'));
        add('debug-restart', t('Reset Chip', '重置芯片'), '', exec('icg.bench.reset'));

        sep(t('Inspect', '检查'));
        add('open-preview', t('Open Chip State Panel', '打开芯片状态面板'), '', exec('icg.bench.openPanel'));
        add('symbol-structure', t('Show Port Wiring', '查看端口接线'), '', exec('icg.bench.ports'));
        add('search', t('Find Devices', '按名字查设备'), '', exec('icg.bench.devices'));
        add('search', t('Lookup ReferenceIds', '反查 ReferenceId'), '', exec('icg.bench.queryIds'));
        add('output', t('Show Device Writes', '查看设备写序列'), '', exec('icg.bench.writes'));
        add('split-horizontal', t('Compare Chips', '多芯片对比'), '', exec('icg.bench.compare'));
        add('save-as', t('Export Stack as Loader', '导出栈数据'), '', exec('icg.bench.exportStack'));

        sep(t('Locate / Server', '定位 / 服务器'));
        add('location', t('Track a Player', '追踪玩家'), '', exec('icg.bench.trackPlayer'));
        add('search', t('Find Hosts by Position', '按坐标找芯片'), '', exec('icg.bench.findAt'));
        if (this.nearOnly) {
            add('filter-filled', t('Show All Hosts', '显示全部芯片'), '', exec('icg.bench.clearNear'));
        } else {
            add('filter', t('Only Hosts Near Me', '只看身边芯片'), '', exec('icg.bench.filterNear'));
        }
        add('sort-precedence', t('Sort Server List', '服务器列表排序'), this.serverSort || 'name', exec('icg.bench.serverSort'));
        add('pulse', t('Ping Server List', 'Ping 服务器列表'), '', exec('icg.bench.pingServers'));

        const pick = await vscode.window.showQuickPick(items, {
            title: t('IC10 Testbench Actions', 'IC10 测试台操作'),
            matchOnDescription: true,
        });
        if (pick && typeof pick.run === 'function') await pick.run();
    }

    // connectionMenu is the connected tree node's action: reconnect,
    // disconnect, open the state panel, or refresh.
    async connectionMenu() {
        if (!this.conn) return this.connect(false);
        const reconnect = t('Reconnect', '重新连接');
        const disconnect = t('Disconnect', '断开连接');
        const panel = t('Open Chip State panel', '打开芯片状态面板');
        const refresh = t('Refresh', '刷新');
        const pick = await vscode.window.showQuickPick([reconnect, disconnect, panel, refresh], {
            placeHolder: t(`Connected to ${this.cfg().host}:${this.cfg().port}`, `已连接 ${this.cfg().host}:${this.cfg().port}`),
        });
        if (pick === reconnect) return this.reconnect();
        if (pick === disconnect) return this.disconnect();
        if (pick === panel) return this.openPanel();
        if (pick === refresh) return this.refresh(true);
    }

    // reconnect drops the socket and connects again, keeping the pinned chip and
    // the live-update toggle.
    async reconnect() {
        const sel = this.sel;
        const watching = this.watching;
        this.disconnect();
        this.sel = sel;
        const c = await this.connect(false);
        if (c && watching && !this.watching) this.toggleWatch();
        return c;
    }

    setStatus(connected) {
        if (!this.status) return;
        const chip = this.state && this.state.chip;
        let name = chip ? chip.name || chip.prefab || `chip#${chip.index}` : '';
        if (!name && this.noChip) {
            name = t('no chip', '无芯片');
        }
        this.status.text = connected ? `$(circuit-board) IC10: ${name || t('game', '游戏')}` : '$(circuit-board) IC10';
        this.status.tooltip = connected
            ? t('IC10 testbench connected — click to open the panel', 'IC10 测试台已连接——点击打开面板')
            : t('IC10 testbench disconnected — click to open the panel', 'IC10 测试台未连接——点击打开面板');
        this.status.color = connected ? undefined : new vscode.ThemeColor('disabledForeground');
        this.status.show();
    }

    // -- commands ---------------------------------------------------------

    async refresh(interactive) {
        const c = await this.connect(true);
        if (!c) {
            if (interactive) vscode.window.showWarningMessage(t('IC10: not connected to the game.', 'IC10: 未连接到游戏。'));
            return;
        }
        try {
            this.noChip = false;
            try {
                this.server = await c.call('server', {});
            } catch (err) {
                this.server = undefined; // older mod without the `server` command
            }
            if (this.server && this.server.address) this.lookupGeo(this.server.address);
            try {
                const sl = await c.call('serverlist', {});
                this.serverList = (sl && sl.servers) || [];
            } catch (err) {
                this.serverList = [];
            }
            const list = await c.call('chip.list', {}).catch(() => ({ chips: [] }));
            const all = list.chips || [];
            // Drop a stale pinned selection against the full list (the game
            // restarted and the id may now belong to a different holder).
            if (this.sel && !all.some((ch) => this.sameSel(ch, this.sel))) {
                this.sel = undefined;
                this.persistSel();
            }
            if (all.length === 0) {
                // No programmable chip in this world: a normal state, not an
                // error. Clear the panel, show it in the tree, and say so once.
                this.chips = all;
                this.noChip = true;
                this.sel = undefined;
                this.state = undefined;
                if (this.tree) this.tree.refresh();
                this.renderPanel();
                this.setStatus(true);
                if (interactive) {
                    vscode.window.showInformationMessage(t(
                        'IC10: connected, but this world has no programmable chip.',
                        'IC10: 已连接，但当前世界没有可编程芯片。'
                    ));
                }
                return;
            }
            this.chips = this.nearOnly ? await this.filterNear(c, all) : all;
            let st;
            try {
                st = await this.fetchState(c);
            } catch (err) {
                if (this.sel) {
                    // A pinned chip that vanished (world change / despawn) makes
                    // `state` fail; forget it and retry against the default.
                    this.sel = undefined;
                    this.persistSel();
                    try {
                        st = await this.fetchState(c);
                    } catch (err2) {
                        if (!isNoChip(err2)) throw err2;
                    }
                } else if (!isNoChip(err)) {
                    throw err;
                }
                // Only a genuinely empty world has "no programmable chip": a
                // no-chip error while hosts exist just means nothing is selected,
                // so keep the chip list visible instead of hiding it.
                if (!this.chips.length) this.noChip = true;
            }
            this.state = st;
            if (st && !this.sel && st.chip) {
                this.sel = this.chipSel(st.chip);
                this.persistSel();
            }
            if (this.tree) this.tree.refresh();
            this.renderPanel();
            this.setStatus(true);
            this.ensurePrefabs();
            this.updateRunLine();
            this.hydrateWatch();
        } catch (err) {
            this.client.output.appendLine(`IC10 bench refresh failed: ${err.message}`);
            if (interactive) vscode.window.showErrorMessage(t('IC10: refresh failed. See the "IC10 Go" output.', 'IC10: 刷新失败，详见 "IC10 Go" 输出面板。'));
        }
    }

    sameSel(chip, sel) {
        return sel && sel.id !== undefined ? chip.id === sel.id : chip.index === sel.index;
    }

    // persistSel remembers the pinned chip across window reloads.
    persistSel() {
        if (this.store) this.store.update('icg.bench.sel', this.sel || null);
    }

    fetchState(c) {
        const args = { include: ['registers', 'stack', 'devices', 'program', 'errors'], all: true };
        if (this.sel) args.chip = this.sel;
        return c.call('state', args);
    }

    async selectChip(chip) {
        if (!chip) return;
        const c = await this.connect(false);
        if (!c) return;
        try {
            this.sel = this.chipSel(chip);
            this.persistSel();
            await c.call('chip.select', { chip: this.sel });
            await this.refresh(false);
            this.loadNetDevices();
        } catch (err) {
            vscode.window.showErrorMessage(t('IC10: select chip failed: ', 'IC10: 选择芯片失败：') + err.message);
        }
    }

    // lookupGeo resolves the current server IP to a country/flag (cached).
    async lookupGeo(ip) {
        if (!ip) return;
        if (!this.geoCache) this.geoCache = new Map();
        if (this.geoIP === ip && this.geo) return;
        this.geoIP = ip;
        const cached = this.geoCache.get(ip);
        if (cached) {
            this.geo = cached;
            return;
        }
        this.geo = undefined;
        const g = await fetchGeo(ip);
        if (g) {
            this.geoCache.set(ip, g);
            this.geo = g;
            this.saveGeo();
            if (this.tree) this.tree.refresh();
        }
    }

    // saveGeo persists the IP -> country/region cache across windows.
    saveGeo() {
        if (!this.globalStore || !this.geoCache) return;
        const obj = {};
        for (const [ip, g] of this.geoCache) if (g) obj[ip] = g;
        try {
            this.globalStore.update('icg.bench.geo', obj);
        } catch (err) {
            // ignore
        }
    }

    // lookupGeos resolves several IPs (for the server list), cached, 4 at a time.
    async lookupGeos(ips) {
        if (!this.geoCache) this.geoCache = new Map();
        const todo = ips.filter((ip) => ip && !this.geoCache.has(ip));
        if (!todo.length) return;
        for (const ip of todo) this.geoCache.set(ip, null); // mark in-flight
        const queue = todo.slice();
        const worker = async () => {
            while (queue.length) {
                const ip = queue.shift();
                const g = await fetchGeo(ip);
                this.geoCache.set(ip, g || null);
            }
        };
        await Promise.all([worker(), worker(), worker(), worker()]);
        this.saveGeo();
        if (this.tree) this.tree.refresh();
    }

    // copyServer copies the current server address (or Steam host id) to the
    // clipboard.
    copyServer() {
        const s = this.server;
        let text = '';
        if (s) {
            const isHost = s.role === 'server';
            const host = s.address || (isHost ? s.localIp : '');
            text = host ? (s.port ? `${host}:${s.port}` : host) : '';
            if (!text) text = [s.hostSteamId, s.hostId, s.lobby].find((v) => v && v !== '0' && v !== '-1') || '';
        }
        if (!text) {
            vscode.window.showInformationMessage(t('IC10: no server address yet.', 'IC10: 还没有服务器地址。'));
            return;
        }
        vscode.env.clipboard.writeText(text);
        vscode.window.setStatusBarMessage(t(`IC10: copied ${text}`, `IC10: 已复制 ${text}`), 3000);
    }

    // copyAddress copies an arbitrary address string (server-list rows).
    copyAddress(text) {
        if (!text) return this.copyServer();
        vscode.env.clipboard.writeText(text);
        vscode.window.setStatusBarMessage(t(`IC10: copied ${text}`, `IC10: 已复制 ${text}`), 3000);
    }

    // pickServerSort lets the user choose the server-list order (persisted).
    async pickServerSort() {
        const opts = [
            ['name', t('Name', '名称')],
            ['players', t('Players', '人数')],
            ['latency', t('Latency', '延迟')],
            ['country', t('Country / region', '国别 / 地区')],
            ['password', t('No password first', '无密码优先')],
            ['address', t('IP address', 'IP 地址')],
        ];
        const pick = await vscode.window.showQuickPick(
            opts.map(([value, label]) => ({ label, value })),
            { title: t('Sort the server list', '服务器列表排序') }
        );
        if (!pick) return;
        this.serverSort = pick.value;
        if (this.store) this.store.update('icg.bench.serverSort', this.serverSort);
        if (this.tree) this.tree.refresh();
    }

    // pingAll refreshes RakNet pings for the server list (uncached or stale),
    // 24 at a time. force re-pings everything.
    async pingAll(force) {
        const list = this.serverList || [];
        if (!list.length || this.pinging) return;
        if (!this.pingCache) this.pingCache = new Map();
        const TTL = 120000;
        const now = Date.now();
        const todo = list.filter((s) => {
            if (!s.address || !s.port) return false;
            const c = this.pingCache.get(`${s.address}:${s.port}`);
            return force || !c || now - c.at > TTL;
        });
        if (!todo.length) return;
        this.pinging = { done: 0, total: todo.length };
        if (this.tree) this.tree.refresh();
        const queue = todo.slice();
        const worker = async () => {
            while (queue.length) {
                const s = queue.shift();
                const rtt = await raknetPing(s.address, s.port, 2000);
                this.pingCache.set(`${s.address}:${s.port}`, { rtt, at: Date.now() });
                this.pinging.done++;
                if (this.pinging.done % 10 === 0 && this.tree) this.tree.refresh();
            }
        };
        await Promise.all(Array.from({ length: 24 }, worker));
        this.pinging = undefined;
        if (this.tree) this.tree.refresh();
    }

    // push compiles/uploads the active program to the chip and reports whether
    // it succeeded, so callers (pushAndBreak) can chain a pause + reset.
    async push() {
        const prog = this.client.activeProgram();
        if (!prog) return false;
        const doc = prog.doc;
        const conn = await this.connect(false);
        if (!conn) return false;

        // Raw IC10 (.ic/.ic10): upload verbatim, no compile. Trailing newlines
        // are trimmed so the chip does not gain an empty last line.
        if (prog.raw) {
            const code = doc.getText().replace(/\r?\n+$/, '');
            // Raw IC10 is uploaded verbatim, so its runtime line numbers are the
            // source's: an identity map lets the run-line highlight work here too.
            const nLines = code.split('\n').length;
            const map = new Array(nLines + 1);
            for (let i = 0; i <= nLines; i++) map[i] = i;
            this.setProgramMap(doc, map);
            try {
                const r = await conn.call('push', { code });
                vscode.window.setStatusBarMessage(
                    t(`IC10: uploaded ${r.lines || 0} lines (raw IC10)`,
                      `IC10: 已上传 ${r.lines || 0} 行（原始 IC10）`),
                    4000
                );
                await this.refresh(false);
                return true;
            } catch (err) {
                this.client.output.appendLine(`IC10 bench push (raw) failed: ${err.message}`);
                vscode.window.showErrorMessage(t('IC10: upload failed. See the "IC10 Go" output.', 'IC10: 上传失败，详见 "IC10 Go" 输出面板。'));
                return false;
            }
        }

        return await this.client.withTempFile(doc, async (tmp) => {
            const args = ['build', '--json', ...this.client.buildFlags(this.client.config()), tmp];
            const res = await this.client.execCli(args);
            let out;
            try {
                out = JSON.parse(res.stdout);
            } catch (err) {
                this.client.output.appendLine(`=== push: compile failed ===\n${res.stderr || res.stdout}`);
                this.client.output.show(true);
                vscode.window.showErrorMessage(t('IC10: compile failed. See the "IC10 Go" output.', 'IC10: 编译失败，详见 "IC10 Go" 输出面板。'));
                return false;
            }
            if (!out.ok) {
                this.client.output.appendLine(`=== push: ${path.basename(doc.fileName)} has errors ===`);
                for (const d of out.diagnostics || []) {
                    const at = d.range && d.range.start ? `${d.range.start.line}:${d.range.start.col}` : '?';
                    this.client.output.appendLine(`${at} ${d.severity}: ${d.message}${d.code ? ' [' + d.code + ']' : ''}`);
                }
                this.client.output.show(true);
                vscode.window.showErrorMessage(t('IC10: cannot upload, the program has errors.', 'IC10: 程序有错误，无法上传。'));
                return false;
            }
            // A source with several `chip` blocks returns one entry per block;
            // ask which block to upload (the CLI equivalent is `push --as NAME`).
            let code = out.code;
            let lineMap = out.lineMap;
            let vars = out.vars;
            let data = programDataForChip(out, undefined);
            let chipLabel = '';
            if (Array.isArray(out.chips) && out.chips.length > 1) {
                const item = await vscode.window.showQuickPick(
                    out.chips.map((c, i) => ({
                        label: c.name || `chip ${i + 1}`,
                        description: t(`${(c.lines || []).length} lines`, `${(c.lines || []).length} 行`),
                        index: i,
                    })),
                    { placeHolder: t('Choose a chip block to upload', '选择要上传的芯片块') }
                );
                if (!item) return false;
                const c = out.chips[item.index];
                code = c.code;
                lineMap = c.lineMap;
                vars = c.vars;
                data = programDataForChip(out, c);
                chipLabel = c.name || '';
            }
            const loaders =
                (data &&
                    (Array.isArray(data.loaders) && data.loaders.some((l) => l && l.trim())
                        ? data.loaders
                        : data.loader
                          ? [data.loader]
                          : [])) ||
                [];
            if (Array.isArray(lineMap) && lineMap.length) {
                this.setProgramMap(doc, lineMap, vars);
            } else {
                this.clearProgramMap();
            }
            this.programData = data || undefined;
            try {
                const r = await conn.call('push', {
                    code: (code || '').replace(/\r?\n+$/, ''),
                    loaders: (loaders || []).map((l) => (l || '').replace(/\r?\n+$/, '')),
                });
                const lines = r.lines || 0;
                const tail = chipLabel ? ` [${chipLabel}]` : '';
                const loaderNote = loaders.length ? ` (+${loaders.length} loader)` : '';
                const note = this.scoreNote(out);
                vscode.window.setStatusBarMessage(
                    t(`IC10: uploaded ${lines} lines${tail}${loaderNote}${note}`,
                        `IC10: 已上传 ${lines} 行${tail}${loaders.length ? `（+${loaders.length} 段 loader）` : ''}${note}`),
                    4000
                );
                await this.refresh(false);
                return true;
            } catch (err) {
                this.client.output.appendLine(`IC10 bench push failed: ${err.message}`);
                vscode.window.showErrorMessage(t('IC10: upload failed. See the "IC10 Go" output.', 'IC10: 上传失败，详见 "IC10 Go" 输出面板。'));
                return false;
            }
        });
    }

    // pushAndBreak uploads the program, then pauses the world and resets the
    // chip so its PC sits at line 1. Without the pause, a running chip races
    // straight back into its main loop and the debug highlight never rests at
    // the entry, which makes stepping from the top impossible.
    async pushAndBreak() {
        const ok = await this.push();
        if (!ok) return;
        const conn = await this.connect(false);
        if (!conn) return;
        try {
            const args = {};
            if (this.sel) args.chip = this.sel;
            await conn.call('pause', { on: true });
            await conn.call('reset', args);
            await this.refresh(false);
            this.revealRunLine();
            vscode.window.setStatusBarMessage(t('IC10: uploaded, paused at line 1', 'IC10: 已上传，暂停在第一行'), 4000);
        } catch (err) {
            this.client.output.appendLine(`IC10 bench push-and-break failed: ${err.message}`);
            vscode.window.showErrorMessage(t('IC10: pause/reset failed. See the "IC10 Go" output.', 'IC10: 暂停/复位失败，详见 "IC10 Go" 输出面板。'));
        }
    }

    // pull downloads the selected chip's current IC10 source into a new editor,
    // mirroring push. The user can then decompile it back to .icg or save it.
    async pull() {
        const conn = await this.connect(false);
        if (!conn) return;
        let r;
        try {
            const args = {};
            if (this.sel) args.chip = this.sel;
            r = await conn.call('program', args);
        } catch (err) {
            this.client.output.appendLine(`IC10 bench pull failed: ${err.message}`);
            vscode.window.showErrorMessage(t('IC10: download failed. See the "IC10 Go" output.', 'IC10: 下载失败，详见 "IC10 Go" 输出面板。'));
            return;
        }
        const code = r.code || '';
        if (!code.trim()) {
            vscode.window.showWarningMessage(t('IC10: the chip has no program to download.', 'IC10: 芯片没有可下载的程序。'));
            return;
        }
        const chip = this.state && this.state.chip;
        const name = chip ? chip.name || chip.prefab || `chip#${chip.index}` : t('chip', '芯片');
        const lines = r.lines || code.replace(/\r/g, '').split('\n').length;
        const doc = await vscode.workspace.openTextDocument({ content: code, language: 'ic10' });
        await vscode.window.showTextDocument(doc, { viewColumn: vscode.ViewColumn.Beside, preview: false });
        // The pulled source IS the chip's live IC10, so its line numbers are the
        // source's: record an identity map, so the run-line highlight + step
        // controls work on the downloaded program without re-uploading it.
        const nLines = code.replace(/\r/g, '').split('\n').length;
        const idMap = new Array(nLines + 1);
        for (let i = 0; i <= nLines; i++) idMap[i] = i;
        this.setProgramMap(doc, idMap);
        this.updateRunLine();
        this.client.output.appendLine(`=== download: ${name} (${lines} lines) ===\n${code}`);
        const decompile = t('Decompile to .icg', '反编译为 .icg');
        const save = t('Save as…', '另存为…');
        const pick = await vscode.window.showInformationMessage(
            t(`IC10: downloaded ${lines} lines from ${name}.`, `IC10: 已从 ${name} 下载 ${lines} 行。`),
            decompile,
            save
        );
        if (pick === decompile) await vscode.commands.executeCommand('icg.decompile');
        else if (pick === save) await vscode.commands.executeCommand('workbench.action.files.saveAs');
    }

    async togglePause() {
        const c = await this.connect(false);
        if (!c) return;
        const want = !(this.state && this.state.paused);
        try {
            const r = await c.call('pause', { on: want });
            await this.refresh(false);
            const actual = r && typeof r.paused === 'boolean' ? r.paused : (this.state && this.state.paused);
            if (want && actual !== true) {
                vscode.window.showWarningMessage(t(
                    'IC10: the game refused to pause (only the host of a single-player or client-less server can). Stepping will not be deterministic.',
                    'IC10: 游戏拒绝了暂停（只有单机 / 无客户端连接的房主才能暂停），单步将不确定。'
                ));
            }
        } catch (err) {
            vscode.window.showErrorMessage(t('IC10: pause failed: ', 'IC10: 暂停失败：') + err.message);
        }
    }

    // ensurePaused pauses the world for deterministic stepping and returns
    // whether it is paused. A refused pause (multiplayer) is warned once.
    async ensurePaused(conn) {
        if (this.state && this.state.paused) return true;
        try {
            const r = await conn.call('pause', { on: true });
            const actual = r && typeof r.paused === 'boolean' ? r.paused : true;
            if (!actual) {
                vscode.window.showWarningMessage(t(
                    'IC10: could not pause the game (only the host of a single-player or client-less server can); stepping will not be deterministic.',
                    'IC10: 无法暂停游戏（只有单机 / 无客户端连接的房主才能暂停），单步将不确定。'
                ));
            }
            return actual;
        } catch (err) {
            // Not fatal: run still advances the chip.
            return false;
        }
    }

    // runTicks advances the selected chip by n game ticks (128 instructions
    // each). Stepping is deterministic while the world is paused, so pause it
    // first when needed.
    async runTicks(n) {
        const conn = await this.connect(false);
        if (!conn) return;
        await this.ensurePaused(conn);
        const args = { ticks: Math.max(1, Math.floor(n) || 1) };
        if (this.sel) args.chip = this.sel;
        try {
            const r = await conn.call('run', args);
            // The mod always returns an `error` object; only a non-empty code,
            // a compilation error, or a real line (> 0) means the chip errored.
            // (The game reports line 0 / lineText "0" when there is no error.)
            const cerr = r && r.error;
            const errored = typeof cerr === 'string'
                ? cerr !== ''
                : !!(cerr && (cerr.code || cerr.compilation || (Number(cerr.line) || 0) > 0));
            if (errored) {
                this.client.output.appendLine(`IC10 bench run: ${JSON.stringify(cerr)}`);
                vscode.window.showErrorMessage(t('IC10: chip error while running. See the "IC10 Go" output.', 'IC10: 运行中芯片报错，详见 "IC10 Go" 输出面板。'));
            }
            await this.refresh(false);
        } catch (err) {
            this.client.output.appendLine(`IC10 bench run failed: ${err.message}`);
            vscode.window.showErrorMessage(t('IC10: run failed. See the "IC10 Go" output.', 'IC10: 运行失败，详见 "IC10 Go" 输出面板。'));
        }
    }

    // stepIns advances the selected chip by a single instruction (the mod's
    // `trace` runs Execute(1) per step), so a debugger can follow the PC line by
    // line. Pause first for determinism, as with runTicks.
    async stepIns() {
        const conn = await this.connect(false);
        if (!conn) return;
        await this.ensurePaused(conn);
        const args = { n: 1 };
        if (this.sel) args.chip = this.sel;
        try {
            await conn.call('trace', args);
            await this.refresh(false);
            this.revealRunLine();
        } catch (err) {
            this.client.output.appendLine(`IC10 bench step-ins failed: ${err.message}`);
            vscode.window.showErrorMessage(t('IC10: step failed. See the "IC10 Go" output.', 'IC10: 单步失败，详见 "IC10 Go" 输出面板。'));
        }
    }

    // runToLine runs the chip forward until its PC reaches the source line under
    // the cursor. The line map is stored as IC10-line -> source-line, so invert
    // it to the IC10 line to stop at, then let the mod step there in one round
    // trip (stepping one instruction at a time from here would cost a round trip
    // each). It only moves a chip the tool can drive, so it does nothing useful
    // from a multiplayer client, same as the other step commands. Pauses first,
    // like them.
    async runToLine() {
        const ed = vscode.window.activeTextEditor;
        if (!ed) return;
        const conn = await this.connect(false);
        if (!conn) return;
        const target = ed.selection.active.line + 1; // the map is 1-based
        const line = this.runtimeLine(ed.document, target);
        if (line == null) {
            vscode.window.showWarningMessage(t(
                'IC10: no line map for this document — upload or pull the program first, so "run to cursor" knows the IC10 line.',
                'IC10: 该文档没有行映射——请先上传或拉取程序，"运行到光标"才知道对应的 IC10 行。'
            ));
            return;
        }
        await this.ensurePaused(conn);
        const args = { line, max: 20000 };
        if (this.sel) args.chip = this.sel;
        try {
            const r = await conn.call('runTo', args);
            const cerr = r && r.error;
            const errored = typeof cerr === 'string'
                ? cerr !== ''
                : !!(cerr && (cerr.code || cerr.compilation || (Number(cerr.line) || 0) > 0));
            if (errored) {
                this.client.output.appendLine(`IC10 bench run-to-line: ${JSON.stringify(cerr)}`);
                vscode.window.showErrorMessage(t('IC10: chip error while running to the cursor. See the "IC10 Go" output.', 'IC10: 运行到光标时报错，详见 "IC10 Go" 输出面板。'));
            } else if (r && r.reached === false) {
                vscode.window.showWarningMessage(t(
                    `IC10: the chip did not reach the cursor line (stopped at line ${Number(r.line) + 1} after ${r.steps} instructions).`,
                    `IC10: 芯片没有走到光标所在行（执行 ${r.steps} 条后停在第 ${Number(r.line) + 1} 行）。`
                ));
            }
            await this.refresh(false);
            this.revealRunLine();
        } catch (err) {
            this.client.output.appendLine(`IC10 bench run-to-line failed: ${err.message}`);
            vscode.window.showErrorMessage(t('IC10: run to cursor failed. See the "IC10 Go" output.', 'IC10: 运行到光标失败，详见 "IC10 Go" 输出面板。'));
        }
    }

    // promptSetValue asks for a new value for a register or a stack slot and
    // pokes it into the chip (the mod's `setreg`). The watch, register and stack
    // rows all use it: a paused chip keeps the value, so a program can be
    // steered by hand. `target` is {reg} or {stack}, plus the current value.
    async promptSetValue(target) {
        if (!target) return;
        const conn = await this.connect(false);
        if (!conn) return;
        const isStack = target.stack !== undefined && target.stack !== null;
        const label = isStack ? `stack[${target.stack}]` : target.reg;
        const cur = target.value;
        const input = await vscode.window.showInputBox({
            prompt: t(`New value for ${label}`, `${label} 的新值`),
            value: cur === undefined || cur === null || cur === '' ? '' : String(cur),
            validateInput: (s) => (s.trim() === '' || isNaN(Number(s)) ? t('enter a number', '请输入数字') : undefined),
        });
        if (input === undefined) return;
        await this.ensurePaused(conn);
        const args = { value: Number(input) };
        if (isStack) args.stack = target.stack;
        else args.reg = target.reg;
        if (this.sel) args.chip = this.sel;
        try {
            await conn.call('setreg', args);
            await this.refresh(false);
        } catch (err) {
            this.client.output.appendLine(`IC10 bench set value failed: ${err.message}`);
            vscode.window.showErrorMessage(t('IC10: could not change the value. See the "IC10 Go" output.', 'IC10: 改值失败，详见 "IC10 Go" 输出面板。'));
        }
    }

    // reset clears the chip's registers, PC and error state (the stack is kept).
    async reset() {
        const conn = await this.connect(false);
        if (!conn) return;
        const args = {};
        if (this.sel) args.chip = this.sel;
        try {
            await conn.call('reset', args);
            await this.refresh(false);
        } catch (err) {
            this.client.output.appendLine(`IC10 bench reset failed: ${err.message}`);
            vscode.window.showErrorMessage(t('IC10: reset failed. See the "IC10 Go" output.', 'IC10: 重置失败，详见 "IC10 Go" 输出面板。'));
        }
    }

    // showPorts opens a panel describing how the selected chip's ports (d0..d5
    // over two cable networks) are wired, from the mod's `ports` diagnostic.
    async showPorts() {
        const c = await this.connect(false);
        if (!c) return;
        const args = {};
        if (this.sel) args.chip = this.sel;
        let r;
        try {
            r = await c.call('ports', args);
        } catch (err) {
            this.client.output.appendLine(`IC10 bench ports failed: ${err.message}`);
            vscode.window.showErrorMessage(t('IC10: ports failed. See the "IC10 Go" output.', 'IC10: 读取端口失败，详见 "IC10 Go" 输出面板。'));
            return;
        }
        if (this.portsPanel) {
            this.portsPanel.webview.html = this.portsHtml(r);
        } else {
            this.portsPanel = vscode.window.createWebviewPanel(
                'icg.benchPorts',
                t('IC10 Port Wiring', 'IC10 端口接线'),
                vscode.ViewColumn.Beside,
                { enableScripts: true }
            );
            this.portsPanel.webview.html = this.portsHtml(r);
            this.portsPanel.onDidDispose(() => {
                this.portsPanel = undefined;
            });
            this.portsPanel.webview.onDidReceiveMessage((m) => {
                if (m && m.type === 'refresh') this.showPorts();
            });
        }
    }

    // Network devices that a script addresses by ReferenceId / batch (lb/lbn),
    // even when they are not wired to a port. Runs `find` and shows a picker.
    async showDevices() {
        const c = await this.connect(false);
        if (!c) return;
        const name = await vscode.window.showInputBox({
            prompt: t('Filter by device name (optional)', '按设备名过滤（可留空）'),
            placeHolder: 'mem1',
        });
        if (name === undefined) return;
        const args = name ? { name } : {};
        let r;
        try {
            r = await c.call('find', args);
        } catch (err) {
            this.client.output.appendLine(`IC10 bench find failed: ${err.message}`);
            vscode.window.showErrorMessage(t('IC10: find failed. See the "IC10 Go" output.', 'IC10: 查询设备失败，详见 "IC10 Go" 输出面板。'));
            return;
        }
        const devs = r.devices || [];
        if (!devs.length) {
            vscode.window.showInformationMessage(t('IC10: no devices found.', 'IC10: 没找到设备。'));
            return;
        }
        const items = devs.map((d) => {
            const lg = d.logic || {};
            const num = (v) => (typeof v === 'number' && isFinite(v) ? String(Math.trunc(v)) : v == null ? '' : String(v));
            return {
                label: `$(circuit-board) ${d.id}  ${d.name || d.prefab || ''}`,
                description: d.prefab,
                detail: `PrefabHash=${num(lg.PrefabHash)} Setting=${num(lg.Setting)} On=${num(lg.On)}`,
                id: d.id,
            };
        });
        const pick = await vscode.window.showQuickPick(items, {
            title: t(`IC10 devices (${devs.length})`, `IC10 设备（${devs.length}）`),
            matchOnDetail: true,
        });
        if (!pick) return;
        await vscode.env.clipboard.writeText(String(pick.id));
        vscode.window.showInformationMessage(t(`ReferenceId ${pick.id} copied.`, `已复制 ReferenceId ${pick.id}。`));
    }

    // Scan the active editor for ReferenceIds / hashes and look each up with the
    // mod's `device` command (works for devices not wired to a port).
    async queryIds() {
        const c = await this.connect(false);
        if (!c) return;
        const ed = vscode.window.activeTextEditor;
        if (!ed) {
            vscode.window.showInformationMessage(t('IC10: open a .icg file first.', 'IC10: 先打开一个 .icg 文件。'));
            return;
        }
        const text = ed.document.getText();
        const ids = new Set();
        const re = /\b(?:readById|writeById|clrById|readByIdSlot|writeByIdSlot|deviceById)\s*\(\s*(\d+)/g;
        let m;
        while ((m = re.exec(text))) ids.add(Number(m[1]));
        if (!ids.size) {
            vscode.window.showInformationMessage(t('IC10: no numeric ReferenceIds found in this file.', 'IC10: 当前文件里没找到数字 ReferenceId。'));
            return;
        }
        let r;
        try {
            r = await c.call('device', { ids: [...ids] });
        } catch (err) {
            this.client.output.appendLine(`IC10 bench device failed: ${err.message}`);
            vscode.window.showErrorMessage(t('IC10: device lookup failed. See the "IC10 Go" output.', 'IC10: 反查设备失败，详见 "IC10 Go" 输出面板。'));
            return;
        }
        const items = (r.devices || []).map((d) => ({
            label: `$(circuit-board) ${d.id}  ${d.name || d.prefab || ''}`,
            description: d.present === false ? t('not found', '未找到') : d.prefab,
            id: d.id,
        }));
        const pick = await vscode.window.showQuickPick(items, {
            title: t('IC10: devices referenced by this file', 'IC10: 本文件引用的设备'),
        });
        if (!pick) return;
        await vscode.env.clipboard.writeText(String(pick.id));
        vscode.window.showInformationMessage(t(`ReferenceId ${pick.id} copied.`, `已复制 ReferenceId ${pick.id}。`));
    }

    portsHtml(r) {
        const nonce = String(Date.now()) + Math.random().toString(36).slice(2);
        const chip = r.chip || {};
        const chipName = chip.name || chip.prefab || (chip.index !== undefined ? `chip#${chip.index}` : t('chip', '芯片'));
        const rows = [];
        for (const e of r.lookups || []) {
            if (!e) continue;
            const logic = e.logic && typeof e.logic === 'object'
                ? Object.keys(e.logic).map((k) => `${k}=${e.logic[k]}`).join(' ')
                : '';
            rows.push({
                port: 'd' + e.deviceIndex,
                net: String(e.networkIndex),
                dev: e.name || e.type || '',
                prefab: e.prefab || '',
                logic,
            });
        }
        if (!rows.length) {
            (r.devices || []).forEach((d, i) => {
                if (!d) return;
                rows.push({ port: 'd' + i, net: '0', dev: d.name || d.type || '', prefab: d.prefab || '', logic: '' });
            });
        }
        const body = rows.length
            ? rows
                  .map(
                      (x) =>
                          `<tr><td class="port">${escapeHtml(x.port)}</td><td>${escapeHtml(x.net)}</td><td>${escapeHtml(x.dev)}</td><td>${escapeHtml(x.prefab)}</td><td class="muted">${escapeHtml(x.logic)}</td></tr>`
                  )
                  .join('')
            : `<tr><td colspan="5" class="muted">${t('no ports bound', '没有绑定端口')}</td></tr>`;
        const bindings = (r.bindings || []).filter((b) => b != null).join(' · ');
        const raw = escapeHtml(JSON.stringify(r, null, 1));
        return `<!DOCTYPE html>
<html><head><meta charset="UTF-8">
<meta http-equiv="Content-Security-Policy" content="default-src 'none'; style-src 'unsafe-inline'; script-src 'nonce-${nonce}';">
<style>
  body { font-family: var(--vscode-font-family); color: var(--vscode-foreground); padding: 14px 16px; }
  h1 { font-size: 14px; margin: 0 0 2px; }
  .sub { color: var(--vscode-descriptionForeground); margin-bottom: 12px; }
  table { border-collapse: collapse; width: 100%; }
  th, td { text-align: left; padding: 4px 9px; border-bottom: 1px solid var(--vscode-editorWidget-border, rgba(128,128,128,.25)); vertical-align: top; }
  th { color: var(--vscode-descriptionForeground); font-weight: 500; }
  td.port { font-family: var(--vscode-editor-font-family, monospace); color: var(--vscode-charts-blue, #3794ff); }
  .muted { color: var(--vscode-descriptionForeground); }
  button { font-family: inherit; color: var(--vscode-button-secondaryForeground, var(--vscode-foreground)); background: var(--vscode-button-secondaryBackground, transparent); border: 1px solid var(--vscode-editorWidget-border, rgba(128,128,128,.35)); border-radius: 5px; padding: 3px 10px; cursor: pointer; }
  pre { background: var(--vscode-textCodeBlock-background, rgba(128,128,128,.08)); padding: 10px; border-radius: 6px; overflow: auto; max-height: 320px; }
  details { margin-top: 14px; }
</style></head>
<body>
<h1>${escapeHtml(chipName)}</h1>
<div class="sub">${bindings ? escapeHtml(t('bindings: ', '绑定：') + bindings) : ''} <button id="refresh">${t('Refresh', '刷新')}</button></div>
<table><thead><tr><th>${t('Port', '端口')}</th><th>${t('Net', '网络')}</th><th>${t('Device', '设备')}</th><th>${t('Prefab', '预制体')}</th><th>${t('Logic', '逻辑')}</th></tr></thead><tbody>${body}</tbody></table>
<details><summary>${t('Raw report', '原始报告')}</summary><pre>${raw}</pre></details>
<script nonce="${nonce}">document.getElementById('refresh').addEventListener('click', () => acquireVsCodeApi().postMessage({ type: 'refresh' }));</script>
</body></html>`;
    }

    // showWrites opens a panel with the device-logic writes the program has
    // performed since the last clear (the mod's Harmony write trace). Clear,
    // then Step/Run, then Refresh to see exactly what one tick writes.
    async showWrites(clear) {
        const c = await this.connect(false);
        if (!c) return;
        const args = clear ? { clear: true } : {};
        if (this.sel) args.chip = this.sel;
        let r;
        try {
            r = await c.call('writes', args);
        } catch (err) {
            this.client.output.appendLine(`IC10 bench writes failed: ${err.message}`);
            vscode.window.showErrorMessage(t('IC10: writes failed. See the "IC10 Go" output.', 'IC10: 读取写序列失败，详见 "IC10 Go" 输出面板。'));
            return;
        }
        this.lastWrites = r.writes || [];
        const html = this.writesHtml(r, this.baselineMap());
        if (this.writesPanel) {
            this.writesPanel.webview.html = html;
        } else {
            this.writesPanel = vscode.window.createWebviewPanel(
                'icg.benchWrites',
                t('IC10 Device Writes', 'IC10 设备写序列'),
                vscode.ViewColumn.Beside,
                { enableScripts: true }
            );
            this.writesPanel.webview.html = html;
            this.writesPanel.onDidDispose(() => {
                this.writesPanel = undefined;
                this.writesBaseline = undefined;
            });
            this.writesPanel.webview.onDidReceiveMessage((m) => {
                if (!m) return;
                if (m.type === 'refresh') this.showWrites(false);
                else if (m.type === 'clear') this.showWrites(true);
                else if (m.type === 'baseline') {
                    this.writesBaseline = this.lastWrites || [];
                    this.showWrites(false);
                }
            });
        }
    }

    // writesKey identifies one writable target across snapshots. It mirrors the
    // device label the panel renders (name, else "id:<ReferenceId>").
    writesKey(w) {
        const slot = w.slot !== undefined && w.slot !== null ? w.slot : -1;
        const device = w.device || (w.id ? `id:${w.id}` : '');
        return `${device}|${w.logic || ''}|${slot}`;
    }

    // baselineMap reduces the baseline snapshot to the last value per target.
    baselineMap() {
        if (!this.writesBaseline) return undefined;
        const m = {};
        for (const w of this.writesBaseline) m[this.writesKey(w)] = w.value;
        return m;
    }

    writesHtml(r, baseline) {
        const nonce = String(Date.now()) + Math.random().toString(36).slice(2);
        const all = r.writes || [];
        const max = 500;
        const shown = all.length > max ? all.slice(all.length - max) : all;
        let changedCount = 0;
        const rows = shown
            .map((w) => {
                const device = w.device || (w.id ? `id:${w.id}` : '');
                const logic = w.slot !== undefined && w.slot !== null && w.slot >= 0 ? `${w.logic}[${w.slot}]` : w.logic || '';
                let diff = '';
                let cls = '';
                if (baseline) {
                    const key = `${device}|${w.logic || ''}|${w.slot !== undefined && w.slot !== null ? w.slot : -1}`;
                    const prev = baseline[key];
                    if (prev === undefined) diff = t('new', '新增');
                    else if (prev !== w.value) diff = t('was ', '原 ') + prev;
                    if (diff) {
                        changedCount++;
                        cls = ' class="changed"';
                    }
                }
                return `<tr${cls}><td class="muted">${escapeHtml(String(w.seq))}</td><td>${escapeHtml(device)}</td><td class="port">${escapeHtml(String(logic))}</td><td class="num">${escapeHtml(String(w.value))}</td><td class="muted">${escapeHtml(diff)}</td></tr>`;
            })
            .join('');
        const body = rows || `<tr><td colspan="5" class="muted">${t('no writes recorded', '没有记录到写入')}</td></tr>`;
        const note = all.length > shown.length ? `<p class="muted">${escapeHtml(t(`showing the last ${shown.length} of ${all.length}`, `显示最近 ${shown.length} / 共 ${all.length} 条`))}</p>` : '';
        const diffNote = baseline
            ? `<p class="muted">${escapeHtml(t(`${changedCount} changed vs baseline`, `与基线相比 ${changedCount} 处不同`))}</p>`
            : '';
        return `<!DOCTYPE html>
<html><head><meta charset="UTF-8">
<meta http-equiv="Content-Security-Policy" content="default-src 'none'; style-src 'unsafe-inline'; script-src 'nonce-${nonce}';">
<style>
  body { font-family: var(--vscode-font-family); color: var(--vscode-foreground); padding: 14px 16px; }
  h1 { font-size: 14px; margin: 0 0 8px; }
  table { border-collapse: collapse; width: 100%; }
  th, td { text-align: left; padding: 3px 9px; border-bottom: 1px solid var(--vscode-editorWidget-border, rgba(128,128,128,.25)); }
  th { color: var(--vscode-descriptionForeground); font-weight: 500; position: sticky; top: 0; background: var(--vscode-editor-background); }
  td.num { text-align: right; font-family: var(--vscode-editor-font-family, monospace); font-variant-numeric: tabular-nums; }
  td.port { font-family: var(--vscode-editor-font-family, monospace); color: var(--vscode-charts-blue, #3794ff); }
  tr.changed { background: var(--vscode-diffEditor-insertedLineBackground, rgba(63,185,80,.12)); }
  .muted { color: var(--vscode-descriptionForeground); }
  button { font-family: inherit; color: var(--vscode-button-secondaryForeground, var(--vscode-foreground)); background: var(--vscode-button-secondaryBackground, transparent); border: 1px solid var(--vscode-editorWidget-border, rgba(128,128,128,.35)); border-radius: 5px; padding: 3px 10px; cursor: pointer; margin-right: 6px; }
  label { color: var(--vscode-descriptionForeground); margin-left: 6px; }
  body.only-changed tr:not(.changed) { display: none; }
</style></head>
<body>
<h1>${t('Device writes since the last clear', '自上次清空以来的设备写入')}</h1>
<div><button id="refresh">${t('Refresh', '刷新')}</button><button id="clear">${t('Clear', '清空')}</button><button id="baseline">${t('Set baseline', '设为基线')}</button><label><input type="checkbox" id="onlyChanged" /> ${t('changed only', '只看变化')}</label></div>
${note}${diffNote}
<table><thead><tr><th>${t('Seq', '序号')}</th><th>${t('Device', '设备')}</th><th>${t('Logic', '逻辑')}</th><th>${t('Value', '值')}</th><th>${t('Diff', '差异')}</th></tr></thead><tbody>${body}</tbody></table>
<script nonce="${nonce}">
  const vscode = acquireVsCodeApi();
  document.getElementById('refresh').addEventListener('click', () => vscode.postMessage({ type: 'refresh' }));
  document.getElementById('clear').addEventListener('click', () => vscode.postMessage({ type: 'clear' }));
  document.getElementById('baseline').addEventListener('click', () => vscode.postMessage({ type: 'baseline' }));
  document.getElementById('onlyChanged').addEventListener('change', (e) => {
    document.body.className = e.target.checked ? 'only-changed' : '';
  });
</script>
</body></html>`;
    }

    // showCompare opens a panel that shows every chip's state side by side, so
    // a multi-chip program (chips talking over a bus) can be watched at once.
    showCompare() {
        if (this.comparePanel) {
            this.comparePanel.reveal(vscode.ViewColumn.Beside);
        } else {
            this.comparePanel = vscode.window.createWebviewPanel(
                'icg.benchCompare',
                t('IC10 Chips', 'IC10 多芯片对比'),
                vscode.ViewColumn.Beside,
                { enableScripts: true, retainContextWhenHidden: true }
            );
            this.comparePanel.webview.html = this.compareHtml();
            this.comparePanel.onDidDispose(() => {
                this.comparePanel = undefined;
                this.stopCompare();
            });
            this.comparePanel.webview.onDidReceiveMessage((m) => {
                if (!m) return;
                if (m.type === 'refresh') this.refreshCompare();
                else if (m.type === 'live') this.toggleCompareLive();
                else if (m.type === 'select' && m.index !== undefined) this.selectChip({ index: m.index });
            });
        }
        this.refreshCompare();
    }

    async refreshCompare() {
        if (!this.comparePanel) return;
        const c = await this.connect(true);
        if (!c) {
            this.comparePanel.webview.postMessage({ type: 'compare', connected: false, chips: [] });
            return;
        }
        let chips = [];
        try {
            chips = ((await c.call('chip.list', {})).chips) || [];
        } catch (err) {
            this.client.output.appendLine(`IC10 compare chip.list failed: ${err.message}`);
        }
        const cols = [];
        for (const chip of chips) {
            if (chip.programmable === false) {
                cols.push({ chip });
                continue;
            }
            const sel = chip.id ? { id: chip.id } : { index: chip.index };
            try {
                const st = await c.call('state', {
                    chip: sel,
                    include: ['registers', 'stack', 'devices', 'program', 'errors'],
                });
                cols.push({ chip, state: st });
            } catch (err) {
                cols.push({ chip, error: err.message });
            }
        }
        this.comparePanel.webview.postMessage({ type: 'compare', connected: true, chips: cols });
    }

    toggleCompareLive() {
        this.compareLive = !this.compareLive;
        this.stopCompare();
        if (this.compareLive) {
            const interval = this.cfg().refreshInterval > 0 ? this.cfg().refreshInterval : 500;
            this.compareTimer = setInterval(() => this.refreshCompare(), interval);
        }
        if (this.comparePanel) {
            this.comparePanel.webview.postMessage({ type: 'live', on: this.compareLive });
        }
    }

    stopCompare() {
        if (this.compareTimer) clearInterval(this.compareTimer);
        this.compareTimer = undefined;
    }

    compareHtml() {
        const nonce = String(Date.now()) + Math.random().toString(36).slice(2);
        return `<!DOCTYPE html>
<html><head><meta charset="UTF-8">
<meta http-equiv="Content-Security-Policy" content="default-src 'none'; style-src 'unsafe-inline'; script-src 'nonce-${nonce}';">
<style>
  :root { color-scheme: light dark; }
  body { font-family: var(--vscode-font-family); font-size: var(--vscode-font-size); color: var(--vscode-foreground); margin: 0; }
  header { position: sticky; top: 0; z-index: 2; display: flex; flex-wrap: wrap; align-items: center; gap: 8px; padding: 8px 14px; background: var(--vscode-sideBar-background, var(--vscode-editor-background)); border-bottom: 1px solid var(--vscode-editorWidget-border, rgba(128,128,128,.35)); }
  header .title { font-weight: 600; white-space: nowrap; overflow: hidden; text-overflow: ellipsis; min-width: 0; }
  header button, header label { white-space: nowrap; flex: 0 0 auto; }
  button { font-family: inherit; font-size: inherit; color: var(--vscode-button-secondaryForeground, var(--vscode-foreground)); background: var(--vscode-button-secondaryBackground, transparent); border: 1px solid var(--vscode-editorWidget-border, rgba(128,128,128,.35)); border-radius: 5px; padding: 3px 10px; cursor: pointer; }
  button.active { color: var(--vscode-button-foreground); background: var(--vscode-button-background); border-color: var(--vscode-button-background); }
  #cols { display: flex; gap: 12px; align-items: flex-start; overflow-x: auto; padding: 14px 16px 32px; }
  .col { flex: 0 0 auto; width: 268px; border: 1px solid var(--vscode-editorWidget-border, rgba(128,128,128,.25)); border-radius: 8px; padding: 10px 12px; }
  .chead { display: flex; align-items: center; justify-content: space-between; gap: 8px; margin-bottom: 4px; }
  .cname { font-weight: 600; }
  .line { color: var(--vscode-descriptionForeground); margin-bottom: 6px; font-variant-numeric: tabular-nums; }
  .err { color: var(--vscode-errorForeground, #f14c4c); margin-bottom: 6px; }
  table.regs { width: 100%; border-collapse: collapse; }
  table.regs td { padding: 1px 6px; }
  table.regs tr.special td { color: var(--vscode-charts-orange, #d18616); }
  td.num { text-align: right; font-family: var(--vscode-editor-font-family, monospace); font-variant-numeric: tabular-nums; }
  .port { color: var(--vscode-charts-blue, #3794ff); font-family: var(--vscode-editor-font-family, monospace); }
  .dev { margin-top: 6px; }
  .logic { display: flex; justify-content: space-between; gap: 8px; font-family: var(--vscode-editor-font-family, monospace); font-size: 12px; color: var(--vscode-descriptionForeground); }
  .muted { color: var(--vscode-descriptionForeground); }
  .pill { font-size: 10px; padding: 1px 7px; border-radius: 999px; background: var(--vscode-badge-background); color: var(--vscode-badge-foreground); white-space: nowrap; }
  details { margin-top: 6px; }
  details > summary { cursor: pointer; color: var(--vscode-descriptionForeground); }
  table.regs tr.changed td { background: var(--vscode-diffEditor-insertedLineBackground, rgba(63,185,80,.18)); }
  .spbar { height: 5px; border-radius: 3px; background: var(--vscode-editorWidget-border, rgba(128,128,128,.3)); overflow: hidden; margin: 6px 0 2px; }
  .spbar > div { height: 100%; background: var(--vscode-charts-orange, #d18616); }
  .chead[data-index] { cursor: pointer; }
  header label { color: var(--vscode-descriptionForeground); }
</style></head>
<body>
<header>
  <span class="title">${t('Chips', '芯片')}</span>
  <button id="refresh">${t('Refresh', '刷新')}</button>
  <button id="live">${t('Live', '实时')}</button>
  <label><input type="checkbox" id="diffOnly" /> ${t('diff only', '只看差异')}</label>
</header>
<div id="cols"><p class="muted" style="padding:12px">${t('not connected', '未连接')}</p></div>
<script nonce="${nonce}">
  const vscode = acquireVsCodeApi();
  let live = false;
  let diffOnly = false;
  let prev = {};
  let lastMsg = null;
  document.getElementById('refresh').addEventListener('click', () => vscode.postMessage({ type: 'refresh' }));
  document.getElementById('live').addEventListener('click', () => vscode.postMessage({ type: 'live' }));
  document.getElementById('diffOnly').addEventListener('change', (e) => {
    diffOnly = e.target.checked;
    if (lastMsg) render(lastMsg);
  });
  document.getElementById('cols').addEventListener('click', (e) => {
    const h = e.target && e.target.closest ? e.target.closest('.chead[data-index]') : null;
    if (h) vscode.postMessage({ type: 'select', index: Number(h.getAttribute('data-index')) });
  });
  window.addEventListener('message', (e) => {
    const m = e.data;
    if (!m) return;
    if (m.type === 'live') { live = !!m.on; document.getElementById('live').className = live ? 'active' : ''; return; }
    if (m.type === 'compare') render(m);
  });
  function esc(s) {
    return String(s).replace(/[&<>"']/g, (c) => ({ '&': '&amp;', '<': '&lt;', '>': '&gt;', '"': '&quot;', "'": '&#39;' }[c]));
  }
  function num(v) {
    if (v === null || v === undefined) return '–';
    if (Number.isInteger(v)) return String(v);
    return String(Number(v.toPrecision(10)));
  }
  const ORDER = ['r0','r1','r2','r3','r4','r5','r6','r7','r8','r9','r10','r11','r12','r13','r14','r15','ra','sp'];
  function chipKey(chip) { return chip.id !== undefined && chip.id !== null ? 'id:' + chip.id : 'i:' + chip.index; }
  function col(c, vary, fresh) {
    const chip = c.chip || {};
    const key = chipKey(chip);
    const name = chip.name || chip.prefab || ('chip#' + chip.index);
    let h = '<div class="col"><div class="chead" data-index="' + esc(String(chip.index)) + '" title="${t('select this chip', '选中该芯片')}"><span class="cname">' + esc(name) + '</span><span class="pill">' +
      (chip.programmable === false ? '${t('no chip', '无芯片')}' : '#' + esc(String(chip.index))) + '</span></div>';
    if (c.error) return h + '<div class="err">' + esc(c.error) + '</div></div>';
    const st = c.state;
    if (!st) return h + '</div>';
    h += '<div class="line">' + (st.line !== undefined ? 'line ' + st.line : '') +
      (st.program ? ' / ' + st.program.lines : '') + (st.paused ? ' · paused' : '') + '</div>';
    if (st.errors && (st.errors.code || st.errors.compilation)) {
      h += '<div class="err">' + esc(st.errors.code || 'error') + ' line ' + st.errors.line + '</div>';
    }
    if (st.registers) {
      fresh[key] = {};
      h += '<table class="regs">';
      for (const k of ORDER) {
        if (!(k in st.registers)) continue;
        const v = st.registers[k];
        fresh[key][k] = v;
        if (diffOnly && !vary[k]) continue;
        const was = prev[key] ? prev[key][k] : undefined;
        const changed = was !== undefined && was !== v;
        h += '<tr class="' + (k === 'sp' || k === 'ra' ? 'special ' : '') + (changed ? 'changed' : '') + '"><td>' + k + '</td><td class="num">' + num(v) + '</td></tr>';
      }
      h += '</table>';
    }
    if (st.stack) {
      const sp = st.stack.sp || 0;
      const size = st.stack.size || 512;
      const pct = Math.max(0, Math.min(100, (sp / size) * 100));
      h += '<div class="spbar" title="sp ' + sp + ' / ' + size + '"><div style="width:' + pct.toFixed(1) + '%"></div></div>';
    }
    if (st.devices && st.devices.length) {
      const devs = st.devices.filter((d) => d.present !== false);
      h += '<details><summary>' + devs.length + ' devices</summary>';
      for (const d of devs) {
        h += '<div class="dev"><span class="port">' + esc(d.port) + '</span> <span class="muted">' + esc(d.binding || '') + '</span></div>';
        for (const k of Object.keys(d.logic || {}).sort()) {
          h += '<div class="logic"><span>' + esc(k) + '</span><span>' + num(d.logic[k]) + '</span></div>';
        }
      }
      h += '</details>';
    }
    return h + '</div>';
  }
  function render(m) {
    lastMsg = m;
    const wrap = document.getElementById('cols');
    if (!m.connected) { wrap.innerHTML = '<p class="muted" style="padding:12px">${t('not connected', '未连接')}</p>'; return; }
    const cols = m.chips || [];
    if (!cols.length) { wrap.innerHTML = '<p class="muted" style="padding:12px">${t('no chips', '没有芯片')}</p>'; prev = {}; return; }
    const vary = {};
    for (const k of ORDER) {
      let first;
      let seen = false;
      let differs = false;
      for (const c of cols) {
        const r = c.state && c.state.registers;
        if (!r || !(k in r)) continue;
        if (!seen) { first = r[k]; seen = true; }
        else if (r[k] !== first) differs = true;
      }
      vary[k] = differs;
    }
    const fresh = {};
    wrap.innerHTML = cols.map((c) => col(c, vary, fresh)).join('');
    prev = fresh;
  }
</script>
</body></html>`;
    }

    // buildStackLoader renders stack slots as a pasteable loader, mirroring the
    // compiler's data loader (`put db <slot> <value>`, or `poke` for a chip
    // whose runtime reads its own stack). It returns chunks that each fit the
    // editor line limit, to be run in order.
    buildStackLoader(pairs, access, maxLines) {
        const write = access === 'stack' ? 'poke' : 'put db';
        const limit = maxLines > 0 ? maxLines : 128;
        const lines = pairs.map(([slot, v]) => `${write} ${slot} ${fmtStackValue(v)}`);
        const chunks = [];
        for (let i = 0; i < lines.length; i += limit) {
            chunks.push(lines.slice(i, i + limit).join('\n') + '\n');
        }
        return chunks;
    }

    // exportStack reads the selected chip's stack and writes a loader that
    // reinstalls the chosen slots, so initialized stack data can be moved to
    // another chip or saved. Each <=128-line chunk opens in its own editor and
    // the first is copied to the clipboard.
    async exportStack() {
        const c = await this.connect(false);
        if (!c) return;
        const args = { include: ['stack'] };
        if (this.sel) args.chip = this.sel;
        let st;
        try {
            st = await c.call('state', args);
        } catch (err) {
            this.client.output.appendLine(`IC10 bench stack failed: ${err.message}`);
            vscode.window.showErrorMessage(t('IC10: stack export failed. See the "IC10 Go" output.', 'IC10: 导出栈数据失败，详见 "IC10 Go" 输出面板。'));
            return;
        }
        const stack = st && st.stack;
        if (!stack || !stack.values) {
            vscode.window.showWarningMessage(t('IC10: the chip has no stack to export.', 'IC10: 芯片没有可导出的栈数据。'));
            return;
        }
        const vals = stack.values;
        const keys = Object.keys(vals).map(Number).sort((a, b) => a - b);
        const sp = stack.sp || 0;
        const data = this.programData && this.programData.needed ? this.programData : undefined;
        const options = [];
        if (data && typeof data.start === 'number' && data.start >= 0) {
            options.push({ label: t('Data segment', '数据段'), description: `[${data.start}..${data.end}]`, kind: 'range' });
        }
        options.push({ label: t('Used stack (0..sp)', '已用栈（0..sp）'), description: `0..${sp}`, kind: 'used' });
        options.push({ label: t('Non-zero slots', '非零槽位'), kind: 'nonzero' });
        options.push({ label: t('All slots with a value', '全部有值的槽位'), kind: 'all' });
        const pick = await vscode.window.showQuickPick(options, {
            placeHolder: t('Export which stack range?', '导出哪一段栈数据？'),
        });
        if (!pick) return;
        let slots;
        switch (pick.kind) {
            case 'range':
                slots = [];
                for (let i = data.start; i <= data.end; i++) slots.push(i);
                break;
            case 'used':
                slots = keys.filter((k) => k <= sp);
                break;
            case 'nonzero':
                slots = keys.filter((k) => Number(vals[String(k)]) !== 0);
                break;
            default:
                slots = keys;
        }
        if (!slots.length) {
            vscode.window.showWarningMessage(t('IC10: nothing to export in that range.', 'IC10: 该范围内没有可导出的数据。'));
            return;
        }
        const pairs = slots.map((k) => [k, vals[String(k)] === undefined ? 0 : vals[String(k)]]);
        const access = (this.programData && this.programData.access) || 'get';
        const maxLines = this.client.config().maxLines > 0 ? this.client.config().maxLines : 128;
        const chunks = this.buildStackLoader(pairs, access, maxLines);
        for (const chunk of chunks) {
            const doc = await vscode.workspace.openTextDocument({ content: chunk, language: 'ic10' });
            await vscode.window.showTextDocument(doc, { viewColumn: vscode.ViewColumn.Beside, preview: false });
        }
        await vscode.env.clipboard.writeText(chunks[0]);
        const write = access === 'stack' ? 'poke' : 'put db';
        this.client.output.appendLine(
            `=== stack export: ${pairs.length} slots, ${chunks.length} chunk(s), ${write} ===\n${chunks.join('\n')}`
        );
        vscode.window.setStatusBarMessage(
            t(
                `IC10: exported ${pairs.length} stack slots as ${chunks.length} loader chunk(s) (${write}); first chunk copied`,
                `IC10: 已导出 ${pairs.length} 个栈槽为 ${chunks.length} 段 loader（${write}），首段已复制`
            ),
            6000
        );
    }

    async loadSave() {
        const c = await this.connect(false);
        if (!c) return;
        let saves = [];
        try {
            const r = await c.call('world.saves', {});
            saves = r.saves || [];
        } catch (err) {
            this.client.output.appendLine(`IC10 bench saves failed: ${err.message}`);
        }
        if (!saves.length) {
            vscode.window.showWarningMessage(t('IC10: no saves found.', 'IC10: 未找到存档。'));
            return;
        }
        const pick = await vscode.window.showQuickPick(saves, {
            title: t('Load a save into the game', '在游戏中载入存档'),
            placeHolder: t('save folder', '存档名'),
        });
        if (!pick) return;
        try {
            const r = await c.call('world.load', { save: pick });
            this.client.output.appendLine(`IC10 load "${pick}": ${r.result || ''}`);
            vscode.window.setStatusBarMessage(t('IC10: loading ', 'IC10: 正在载入 ') + pick, 6000);
            setTimeout(() => this.refresh(false), 8000);
        } catch (err) {
            vscode.window.showErrorMessage(t('IC10: load failed: ', 'IC10: 载入失败：') + err.message);
        }
    }

    async toggleWatch() {
        const c = await this.connect(false);
        if (!c) return;
        this.watching = !this.watching;
        if (this.store) this.store.update('icg.bench.watching', this.watching);
        const interval = this.cfg().refreshInterval > 0 ? this.cfg().refreshInterval : 250;
        try {
            await c.call('watch', { on: this.watching, intervalMs: interval, all: true });
            vscode.window.setStatusBarMessage(
                this.watching ? t('IC10: live updates on', 'IC10: 实时更新已开启') : t('IC10: live updates off', 'IC10: 实时更新已关闭'),
                2500
            );
        } catch (err) {
            vscode.window.showErrorMessage(t('IC10: watch failed: ', 'IC10: 开启实时更新失败：') + err.message);
        }
        this.renderPanel();
    }

    onEvent(ev) {
        if (ev.event === 'state' && ev.state) {
            this.state = ev.state;
            if (this.tree) this.tree.refresh();
            this.renderPanel();
            this.setStatus(true);
            this.updateRunLine();
        }
    }

    async setDevice(arg) {
        if (!arg || !arg.logic || (!arg.port && !arg.id)) return;
        const label = arg.port ? arg.port : ('id:' + arg.id);
        const input = await vscode.window.showInputBox({
            title: t(`Set ${label}.${arg.logic}`, `设置 ${label}.${arg.logic}`),
            value: String(arg.value),
            prompt: t('New value', '新的值'),
        });
        if (input === undefined) return;
        const value = Number(input);
        if (!isFinite(value)) {
            vscode.window.showErrorMessage(t('IC10: not a number', 'IC10: 不是合法数字'));
            return;
        }
        const c = await this.connect(false);
        if (!c) return;
        try {
            const w = { logic: arg.logic, value };
            if (arg.port) w.port = arg.port;
            else w.id = Number(arg.id);
            if (arg.slot !== undefined && arg.slot !== null && arg.slot !== '') w.slot = Number(arg.slot);
            if (arg.conn !== undefined && arg.conn !== null && arg.conn !== '') w.conn = Number(arg.conn);
            const setArgs = { writes: [w] };
            if (this.sel) setArgs.chip = this.sel;
            await c.call('set', setArgs);
            await this.refresh(false);
            this.loadNetDevices();
        } catch (err) {
            vscode.window.showErrorMessage(t('IC10: set failed: ', 'IC10: 设置失败：') + err.message);
        }
    }

    // pulseDevice writes 0 then 1 so edge-triggered logic (e.g. a jetpack's
    // Activate) fires.
    async pulseDevice(arg) {
        if (!arg || !arg.logic || (!arg.port && !arg.id)) return;
        const c = await this.connect(false);
        if (!c) return;
        try {
            const w = { logic: arg.logic, value: 1 };
            if (arg.port) w.port = arg.port;
            else w.id = Number(arg.id);
            if (arg.slot !== undefined && arg.slot !== null && arg.slot !== '') w.slot = Number(arg.slot);
            if (arg.conn !== undefined && arg.conn !== null && arg.conn !== '') w.conn = Number(arg.conn);
            const req = { writes: [w], pulse: true };
            if (this.sel) req.chip = this.sel;
            await c.call('set', req);
            await this.refresh(false);
            this.loadNetDevices();
        } catch (err) {
            vscode.window.showErrorMessage(t('IC10: pulse failed: ', 'IC10: 脉冲失败：') + err.message);
        }
    }

    // trackChip points the in-game HUD at a host so the player can follow the
    // compass arrow to the chip (mod >= 0.3.0; F8 toggles the overlay).
    async trackChip(arg) {
        // A tree device row carries an id: track the device rather than a chip.
        if (arg && arg._id !== undefined) return this.trackDevice(arg);
        const chip = (arg && arg._chip) ? arg._chip : arg;
        if (!chip || chip.index === undefined) return;
        const name = chip.name || chip.prefab || `chip#${chip.index}`;
        const res = await this.client.execCli(['testbench', 'hud', '--chip', String(chip.index)]);
        if (res.code !== 0) {
            const msg = (res.stderr || res.stdout || '').trim();
            vscode.window.showErrorMessage(t('IC10: track failed: ', 'IC10: 追踪失败：') + msg);
            return;
        }
        vscode.window.setStatusBarMessage(
            t(`IC10: tracking ${name} in game (F8 toggles the HUD)`,
              `IC10: 游戏中追踪 ${name}（F8 开关 HUD）`), 6000);
    }

    // trackDevice points the in-game HUD at a device by ReferenceId. The mod
    // follows the Thing rather than a fixed position, so a device on a rover keeps
    // the compass on it. `arg` is {id, label} (the panel) or a tree item with _id.
    async trackDevice(arg) {
        const id = arg && arg._id !== undefined ? arg._id : arg && arg.id;
        if (id === undefined || id === null || id === '') return;
        const label = (arg && (arg._label || arg.label)) || '';
        const cli = ['testbench', 'hud', '--id', String(id)];
        if (label) cli.push('--label', label);
        const res = await this.client.execCli(cli);
        if (res.code !== 0) {
            const msg = (res.stderr || res.stdout || '').trim();
            vscode.window.showErrorMessage(t('IC10: track failed: ', 'IC10: 追踪失败：') + msg);
            return;
        }
        const what = label || 'id ' + id;
        vscode.window.setStatusBarMessage(
            t(`IC10: tracking ${what} in game (F8 toggles the HUD)`,
              `IC10: 游戏中追踪 ${what}（F8 开关 HUD）`), 6000);
    }

    // scoreNote renders a build's per-tick numbers for the push status message:
    // the worst tick against the budget, the round length when the loop spans
    // ticks ("how slow is my control loop"), and the grade -- which takes the
    // worse of the line and tick axes. See `ic10c tick --run N` for the measured
    // steady state, which is often far lower than the static worst.
    scoreNote(out) {
        const tick = out && out.tick;
        const sc = out && out.score;
        if (!tick && !sc) return '';
        const parts = [];
        if (tick) {
            const cost = tick.cost || 0;
            const limit = tick.limit || 128;
            parts.push(t(`tick ${cost}/${limit}`, `每 tick ${cost}/${limit}`));
            if (tick.ticksPerRound > 1) {
                parts.push(t(`round ${tick.ticksPerRound} ticks`, `每轮 ${tick.ticksPerRound} tick`));
            }
        }
        if (sc && sc.grade) parts.push(sc.grade);
        return parts.length ? ' · ' + parts.join(' · ') : '';
    }

    // setNear turns the "only hosts within ±4 of me" filter on/off and refreshes.
    async setNear(on) {
        this.nearOnly = !!on;
        vscode.commands.executeCommand('setContext', 'icg.bench.nearOnly', this.nearOnly);
        if (this.nearOnly) {
            vscode.window.setStatusBarMessage(
                t('IC10: showing hosts within ±4 of you', 'IC10: 只显示你 ±4 格内的 host'), 4000);
        }
        await this.refresh(false);
    }

    // filterNear keeps hosts within ±4 blocks of the player on every axis.
    async filterNear(c, all) {
        try {
            const h = await c.call('hud', {});
            this.playerPos = h && h.player ? h.player : undefined;
        } catch (err) {
            // keep the last known position
        }
        const p = this.playerPos;
        if (!p) return all;
        const R = 4;
        return all.filter((ch) =>
            ch.pos &&
            Math.abs(ch.pos.x - p.x) <= R &&
            Math.abs(ch.pos.y - p.y) <= R &&
            Math.abs(ch.pos.z - p.z) <= R);
    }

    // findByPos asks for a coordinate and an optional approximate range, then
    // lists the hosts there: exact (decimals ignored) first, then within range.
    // Picking one selects it, like clicking it in the tree.
    async findByPos() {
        const input = await vscode.window.showInputBox({
            prompt: t('Position "X Y Z" (exact match ignores decimals)', '坐标「X Y Z」（精确匹配忽略小数）'),
            placeHolder: '669 192 -627',
            validateInput: (v) =>
                v.trim().split(/[\s,]+/).filter(Boolean).length === 3 ? undefined : t('need three numbers', '需要三个数字'),
        });
        if (input === undefined) return;
        const xyz = input.trim().split(/[\s,]+/).filter(Boolean).slice(0, 3);
        const range = await vscode.window.showInputBox({
            prompt: t('Approximate range in blocks (blank = exact only)', '大致位置半径（格）；留空 = 只看精确'),
            placeHolder: '12',
        });
        if (range === undefined) return;

        const args = ['testbench', 'locate', '--at', ...xyz, '--json'];
        if (range.trim()) args.push('--range', range.trim());
        const res = await this.client.execCli(args);
        let out;
        try {
            out = JSON.parse(res.stdout);
        } catch (err) {
            this.client.output.appendLine(`=== locate --at failed ===\n${res.stderr || res.stdout}`);
            this.client.output.show(true);
            vscode.window.showErrorMessage(
                t('IC10: find by position failed. See the "IC10 Go" output.', 'IC10: 按坐标查找失败，详见 "IC10 Go" 输出面板。')
            );
            return;
        }
        const exact = out.exact || [];
        const near = out.near || [];
        if (!exact.length && !near.length) {
            vscode.window.showInformationMessage(
                t(`No host near ${xyz.join(' ')}`, `没找到 ${xyz.join(' ')} 附近的 host`)
            );
            return;
        }
        const items = exact
            .map((h) => posPick(h, `$(pinned) ${t('exact', '精确')}`, t('exact', '精确')))
            .concat(near.map((h) => posPick(h, `$(location) ${h.dist.toFixed(1)} m`, `${h.dist.toFixed(1)} m`)));
        const pick = await vscode.window.showQuickPick(items, {
            title: t(`Hosts at ${xyz.join(' ')}`, `${xyz.join(' ')} 附近的 host`),
            placeHolder: t('Select to make it the current chip', '选择后切换为当前芯片'),
        });
        if (pick && pick.chip) this.selectChip(pick.chip);
    }

    // trackPlayer lists the players and points the in-game HUD at the chosen
    // one (the mod reads its position live, so it keeps up as they move).
    async trackPlayer() {
        const c = await this.connect(true);
        if (!c) {
            vscode.window.showWarningMessage(t('IC10: not connected to the game.', 'IC10: 未连接到游戏。'));
            return;
        }
        let players = [];
        try {
            players = ((await c.call('players', {})).players) || [];
        } catch (err) {
            vscode.window.showErrorMessage(t('IC10: players failed: ', 'IC10: 获取玩家失败：') + err.message);
            return;
        }
        if (!players.length) {
            vscode.window.showInformationMessage(t('IC10: no players.', 'IC10: 没有玩家。'));
            return;
        }
        // Group: you, alive-online, alive-offline, body bags, gone; then by name.
        const rank = (p) =>
            p.self ? 0 : p.body ? 3 : p.online !== false ? 1 : (p.trackable ?? !!p.pos) ? 2 : 4;
        players = players.slice().sort((a, b) => {
            const ra = rank(a),
                rb = rank(b);
            if (ra !== rb) return ra - rb;
            return (a.name || '').localeCompare(b.name || '', undefined, { sensitivity: 'base' });
        });
        const items = players.map((p) => {
            const online = p.online !== false; // absent => assume online
            const present = p.trackable != null ? !!p.trackable : p.self || !!p.pos;
            const tags = [];
            let icon;
            if (p.self) {
                icon = '$(account)';
                tags.push(t('you', '你'));
            } else if (p.body) {
                icon = present ? '$(archive)' : '$(circle-slash)';
                tags.push(t('body bag', '尸体袋'));
            } else if (online) {
                icon = '$(person)';
                tags.push(t('online', '在线'));
            } else if (present) {
                icon = '$(person)';
                tags.push(t('offline · body in world', '离线 · 角色在'));
            } else {
                icon = '$(circle-slash)';
                tags.push(t('offline', '离线'));
            }
            if (p.dist != null) tags.push(`${p.dist.toFixed(1)} m`);
            return {
                label: `${icon} ${p.name || t('(unnamed)', '(无名)')}`,
                description: tags.join(' · '),
                player: p,
                present,
            };
        });
        const pick = await vscode.window.showQuickPick(items, {
            title: t('Track a player', '追踪玩家'),
            placeHolder: t('The in-game HUD will point at them', '游戏内 HUD 会指向他'),
        });
        if (!pick) return;
        if (!pick.present) {
            vscode.window.showWarningMessage(
                t(`IC10: ${pick.player.name} has no entity in the world — nothing to track.`,
                  `IC10: ${pick.player.name} 在世界里没有实体，无法追踪。`)
            );
            return;
        }
        const res = await this.client.execCli(['testbench', 'hud', '--player', pick.player.name]);
        if (res.code !== 0) {
            vscode.window.showErrorMessage(
                t('IC10: track failed: ', 'IC10: 追踪失败：') + (res.stderr || res.stdout || '').trim()
            );
            return;
        }
        vscode.window.setStatusBarMessage(t(`IC10: tracking ${pick.player.name}`, `IC10: 正在追踪 ${pick.player.name}`), 5000);
    }

    async runScenario() {
        const pick = await vscode.window.showOpenDialog({
            canSelectMany: false,
            openLabel: t('Run testbench scenario', '运行测试台场景'),
            filters: { 'IC10 testbench': ['json'] },
        });
        if (!pick || !pick.length) return;
        const file = pick[0].fsPath;
        const res = await this.client.execCli(['testbench', 'run', '--json', file]);
        let out;
        try {
            out = JSON.parse(res.stdout);
        } catch (err) {
            this.client.output.appendLine(`=== testbench run failed ===\n${res.stderr || res.stdout}`);
            this.client.output.show(true);
            vscode.window.showErrorMessage(t('IC10: testbench run failed. See the "IC10 Go" output.', 'IC10: 测试台运行失败，详见 "IC10 Go" 输出面板。'));
            return;
        }
        this.showReport(file, out);
    }

    // -- webview panel ----------------------------------------------------

    openPanel() {
        if (this.panel) {
            this.panel.reveal(vscode.ViewColumn.Beside);
            this.renderPanel();
        } else {
            this.panel = vscode.window.createWebviewPanel('icg.benchState', t('IC10 Chip State', 'IC10 芯片状态'), vscode.ViewColumn.Beside, {
                enableScripts: true,
                retainContextWhenHidden: true,
            });
            this.panel.webview.html = this.panelHtml();
            this.panel.onDidDispose(() => {
                this.panel = undefined;
            });
            this.panel.webview.onDidReceiveMessage((m) => this.onPanelMessage(m));
        }
        if (this.cfg().watchOnOpen && !this.watching) this.toggleWatch();
        this.ensurePrefabs();
        this.renderPanel();
        this.loadNetDevices();
    }

    onPanelMessage(m) {
        if (!m) return;
        if (m.type === 'refresh') { this.refresh(true); this.loadNetDevices(); }
        else if (m.type === 'devices') this.showDevices();
        else if (m.type === 'queryIds') this.queryIds();
        else if (m.type === 'watch') this.toggleWatch();
        else if (m.type === 'pause') this.togglePause();
        else if (m.type === 'step') this.runTicks(1);
        else if (m.type === 'stepIns') this.stepIns();
        else if (m.type === 'run') this.runTicks(this.cfg().runTicks);
        else if (m.type === 'setValue') this.promptSetValue(m);
        else if (m.type === 'track') this.trackDevice(m);
        else if (m.type === 'reset') this.reset();
        else if (m.type === 'copyHash' && m.name) this.copyHash(m.name);
        else if (m.type === 'setDevice' && m.logic && (m.port || m.id)) this.setDevice({ port: m.port, id: m.id, conn: m.conn, slot: m.slot, logic: m.logic, value: m.value });
        else if (m.type === 'pulse' && m.logic && (m.port || m.id)) this.pulseDevice({ port: m.port, id: m.id, conn: m.conn, slot: m.slot, logic: m.logic });
    }

    // copyHash puts the source form of a prefab hash on the clipboard.
    copyHash(name) {
        const text = `hash("${name}")`;
        vscode.env.clipboard.writeText(text).then(
            () => vscode.window.setStatusBarMessage(t(`IC10: copied ${text}`, `IC10: 已复制 ${text}`), 3000),
            () => vscode.window.showErrorMessage(t('IC10: could not copy to the clipboard.', 'IC10: 复制到剪贴板失败。'))
        );
    }

    renderPanel() {
        if (!this.panel) return;
        this.panel.webview.postMessage({
            type: 'state',
            state: this.state,
            watch: this.watchVars(),
            connected: !!this.conn,
            watching: this.watching,
            prefabs: this.prefabs || {},
            runTicks: this.cfg().runTicks,
            netDevices: this.netDevices || [],
        });
    }

    // loadNetDevices refreshes the selected chip's data-network device list (the
    // lb/lbn view; devices reachable by ReferenceId even without port wiring) and
    // re-renders the panel.
    async loadNetDevices() {
        if (!this.conn) {
            this.netDevices = [];
            this.renderPanel();
            return;
        }
        try {
            const args = this.sel ? { chip: this.sel } : {};
            const r = await this.conn.call('net', args);
            this.netDevices = r.devices || [];
        } catch {
            this.netDevices = [];
        }
        this.renderPanel();
    }

    panelHtml() {
        const nonce = String(Date.now()) + Math.random().toString(36).slice(2);
        const csp = `default-src 'none'; style-src ${this.panel.webview.cspSource} 'unsafe-inline'; script-src 'nonce-${nonce}';`;
        const i18n = {
            overview: t('Overview', '概览'),
            devices: t('Devices', '设备'),
            network: t('Network', '网络设备'),
            watch: t('Watch', '监视'),
            registers: t('Registers', '寄存器'),
            stack: t('Stack', '栈'),
            program: t('Program', '程序'),
            lines: t('lines', '行'),
            noWatch: t('No watched variables at this line.', '当前行没有可监视的变量。'),
            noDevices: t('No wired devices.', '没有已接线设备。'),
            noNetwork: t('No network devices.', '没有网络设备。'),
            findDevices: t('Find devices…', '查找设备…'),
            lookupIds: t('Lookup IDs', '反查 ID'),
            empty: t('empty', '空'),
            logic: t('logic', '逻辑'),
            slots: t('slots', '槽位'),
            ports: t('ports', '端口'),
            channels: t('Channels', '通道'),
            filterHint: t('Filter…', '筛选…'),
            filterOverview: t('Filter signals…', '筛选信号…'),
            noMatch: t('no match', '没有匹配项'),
            notConnected: t('Not connected.', '未连接。'),
            noChip: t('No chip. Load the test-bench save or pick another chip.', '没有芯片。请载入测试台存档或选择其他芯片。'),
            error: t('Error', '错误'),
            line: t('line', '行'),
            pause: t('Pause', '暂停'),
            resume: t('Resume', '继续'),
            run: t('Run', '运行'),
            reset: t('Reset', '重置'),
            watchOn: t('Watch', '实时'),
            refresh: t('Refresh', '刷新'),
            stepTick: t('Step', '步进'),
            stepIns: t('Ins', '指令'),
            setHint: t('click to set', '点击修改'),
        };
        return `<!DOCTYPE html>
<html lang="en">
<head>
<meta charset="UTF-8">
<meta http-equiv="Content-Security-Policy" content="${csp}">
<meta name="viewport" content="width=device-width, initial-scale=1.0">
<style>
  :root { color-scheme: light dark; }
  * { box-sizing: border-box; }
  body {
    font-family: var(--vscode-font-family);
    font-size: var(--vscode-font-size);
    color: var(--vscode-foreground);
    background: transparent;
    padding: 0; margin: 0;
  }
  .chrome {
    position: sticky; top: 0; z-index: 10;
    background: var(--vscode-sideBar-background, var(--vscode-editor-background));
    border-bottom: 1px solid var(--vscode-editorWidget-border, rgba(128,128,128,.35));
  }
  .topbar {
    display: flex; align-items: center; gap: 10px;
    padding: 8px 14px 6px;
    min-height: 38px;
  }
  .identity { display: flex; align-items: center; gap: 8px; min-width: 0; flex: 1; }
  .dot { width: 8px; height: 8px; border-radius: 50%; background: var(--vscode-disabledForeground); flex: 0 0 auto; }
  .dot.on { background: var(--vscode-testing-iconPassed, #3fb950); box-shadow: 0 0 6px var(--vscode-testing-iconPassed, #3fb950); }
  .title { font-weight: 600; white-space: nowrap; overflow: hidden; text-overflow: ellipsis; min-width: 0; max-width: 38vw; }
  .meta { display: flex; align-items: center; gap: 6px; color: var(--vscode-descriptionForeground); font-size: 11px; white-space: nowrap; flex: 0 0 auto; }
  .meta .line { font-variant-numeric: tabular-nums; }
  .controls { display: flex; align-items: center; gap: 4px; flex: 0 0 auto; }
  .controls .sep { width: 1px; height: 18px; background: var(--vscode-editorWidget-border, rgba(128,128,128,.35)); margin: 0 3px; }
  button {
    font-family: inherit; font-size: 12px;
    color: var(--vscode-button-secondaryForeground, var(--vscode-foreground));
    background: var(--vscode-button-secondaryBackground, transparent);
    border: 1px solid var(--vscode-editorWidget-border, rgba(128,128,128,.35));
    border-radius: 5px; padding: 3px 9px; cursor: pointer; white-space: nowrap;
  }
  button:hover { background: var(--vscode-button-secondaryHoverBackground, rgba(128,128,128,.15)); }
  button.active { color: var(--vscode-button-foreground); background: var(--vscode-button-background); border-color: var(--vscode-button-background); }
  .tabs {
    display: flex; align-items: center; gap: 2px;
    padding: 0 14px; min-height: 32px;
  }
  .tab {
    background: none; border: none; border-bottom: 2px solid transparent; border-radius: 0;
    padding: 6px 10px 5px; color: var(--vscode-descriptionForeground);
    display: inline-flex; align-items: center; gap: 6px;
  }
  .tab:hover { background: var(--vscode-toolbar-hoverBackground, rgba(128,128,128,.12)); color: var(--vscode-foreground); }
  .tab.active { color: var(--vscode-foreground); border-bottom-color: var(--vscode-focusBorder, #007fd4); font-weight: 600; }
  .tab .count { font-size: 10px; padding: 0 5px; border-radius: 999px; background: var(--vscode-badge-background); color: var(--vscode-badge-foreground); font-weight: 500; }
  .tabspacer { flex: 1; }
  #filter {
    font-family: inherit; font-size: 12px;
    color: var(--vscode-input-foreground); background: var(--vscode-input-background);
    border: 1px solid var(--vscode-input-border, rgba(128,128,128,.35));
    border-radius: 5px; padding: 3px 8px; width: 180px; max-width: 34vw;
  }
  #filter:focus { outline: 1px solid var(--vscode-focusBorder, #007fd4); outline-offset: -1px; }
  main { padding: 14px 16px 36px; }
  section.card {
    margin-bottom: 12px; padding: 10px 12px;
    border: 1px solid var(--vscode-editorWidget-border, rgba(128,128,128,.25));
    border-radius: 8px;
    background: var(--vscode-editorWidget-background, rgba(128,128,128,.04));
  }
  h2 {
    display: flex; align-items: center; gap: 8px;
    font-size: 11px; font-weight: 600; text-transform: uppercase; letter-spacing: .08em;
    color: var(--vscode-descriptionForeground); margin: 0 0 8px;
  }
  h2 .pill { margin-left: auto; }
  summary { cursor: pointer; }
  details.card {
    margin-bottom: 10px; padding: 8px 11px;
    border: 1px solid var(--vscode-editorWidget-border, rgba(128,128,128,.25));
    border-radius: 8px; background: var(--vscode-editorWidget-background, rgba(128,128,128,.04));
  }
  details.card > summary {
    font-size: 12px; font-weight: 600; color: var(--vscode-foreground);
    display: flex; align-items: center; gap: 8px; list-style: none;
  }
  details.card > summary::-webkit-details-marker { display: none; }
  details.card > summary::before { content: '▸'; color: var(--vscode-descriptionForeground); width: 10px; }
  details.card[open] > summary::before { content: '▾'; }
  details.card > summary .pill { margin-left: auto; }
  .grid { display: grid; grid-template-columns: repeat(auto-fill, minmax(118px, 1fr)); gap: 5px; }
  .cell {
    display: flex; justify-content: space-between; gap: 8px;
    padding: 4px 9px; border-radius: 5px;
    background: var(--vscode-textCodeBlock-background, rgba(128,128,128,.08));
    border: 1px solid transparent;
  }
  .cell .k { color: var(--vscode-descriptionForeground); }
  .cell .v { font-family: var(--vscode-editor-font-family, monospace); font-variant-numeric: tabular-nums; }
  .cell.special { border-color: var(--vscode-charts-orange, #d18616); }
  .cell.changed, tr.changed { animation: flash 1.1s ease-out; }
  .poke { cursor: pointer; }
  .poke:hover { border-color: var(--vscode-focusBorder, #007fd4); }
  @keyframes flash { 0% { background: var(--vscode-testing-iconPassed, #3fb950); color: #000; } 100% {} }
  table { width: 100%; border-collapse: collapse; }
  th, td { text-align: left; padding: 4px 8px; border-bottom: 1px solid var(--vscode-editorWidget-border, rgba(128,128,128,.22)); vertical-align: middle; }
  th { color: var(--vscode-descriptionForeground); font-weight: 500; font-size: 11px; }
  td.port { font-family: var(--vscode-editor-font-family, monospace); color: var(--vscode-charts-blue, #3794ff); }
  td.num { font-family: var(--vscode-editor-font-family, monospace); text-align: right; font-variant-numeric: tabular-nums; }
  .chans { margin: 6px 0 2px 6px; padding-left: 8px; border-left: 2px solid var(--vscode-editorWidget-border, rgba(128,128,128,.35)); }
  .chans > summary { cursor: pointer; color: var(--vscode-descriptionForeground); font-size: 11px; }
  .chans > summary .pill { margin-left: 6px; }
  .chanrow td:first-child { font-family: var(--vscode-editor-font-family, monospace); color: var(--vscode-charts-purple, #b180d7); }
  table.watch td:first-child { font-family: var(--vscode-editor-font-family, monospace); color: var(--vscode-charts-purple, #b180d7); }
  table.watch td:last-child { text-align: right; color: var(--vscode-descriptionForeground); }
  td input {
    width: 90px; text-align: right; font-family: var(--vscode-editor-font-family, monospace);
    color: var(--vscode-input-foreground); background: var(--vscode-input-background);
    border: 1px solid var(--vscode-input-border, rgba(128,128,128,.35)); border-radius: 4px; padding: 1px 5px;
  }
  .empty { color: var(--vscode-descriptionForeground); font-style: italic; padding: 6px 0; }
  .empty-state { padding: 26px 16px; text-align: center; color: var(--vscode-descriptionForeground); }
  .empty-state button { margin-top: 10px; }
  .muted { color: var(--vscode-descriptionForeground); }
  .hashlabel { cursor: pointer; text-decoration: underline dotted; }
  .trackdev { background: none; border: none; color: var(--vscode-descriptionForeground); cursor: pointer; padding: 0 4px; font-size: 12px; }
  .trackdev:hover { color: var(--vscode-focusBorder, #007fd4); }
  .toolbar { display: flex; align-items: center; gap: 6px; margin-bottom: 10px; flex-wrap: wrap; }
  .toolbar .grow { flex: 1; }
  .pill { font-size: 10px; padding: 1px 7px; border-radius: 999px; background: var(--vscode-badge-background); color: var(--vscode-badge-foreground); white-space: nowrap; }
  details.dev {
    margin: 0 0 6px; padding: 4px 10px; border-radius: 7px;
    border: 1px solid var(--vscode-editorWidget-border, rgba(128,128,128,.25));
    background: var(--vscode-editor-background, transparent);
  }
  details.dev > summary {
    list-style: none; margin: 0; padding: 3px 0;
    text-transform: none; letter-spacing: 0; font-size: var(--vscode-font-size);
    font-weight: 500; display: flex; align-items: center; gap: 7px;
  }
  details.dev > summary::-webkit-details-marker { display: none; }
  details.dev > summary::before { content: '▸'; color: var(--vscode-descriptionForeground); width: 9px; flex: 0 0 auto; }
  details.dev[open] > summary::before { content: '▾'; }
  details.dev > summary .pill { margin-left: auto; }
  details.dev table { margin-top: 4px; }
  details.dev td { padding: 2px 8px; border-bottom: none; }
  tr.logicrow { cursor: pointer; }
  tr.logicrow:hover td { background: var(--vscode-list-hoverBackground, rgba(128,128,128,.12)); }
  td.act { width: 1%; white-space: nowrap; }
  button.pulse { padding: 0 6px; line-height: 1.3; }
  details.slots {
    margin-top: 6px; padding: 3px 9px; border-radius: 6px;
    border: 1px dashed var(--vscode-editorWidget-border, rgba(128,128,128,.35));
  }
  details.slots > summary, details.slot > summary { font-size: 11px; color: var(--vscode-descriptionForeground); }
  details.slot { margin: 2px 0 2px 8px; }
  details.slot table { margin-top: 2px; }
  .dev.empty {
    display: flex; align-items: center; gap: 8px; margin-bottom: 5px; padding: 5px 10px;
    border: 1px dashed var(--vscode-editorWidget-border, rgba(128,128,128,.25));
    border-radius: 7px; color: var(--vscode-descriptionForeground);
  }
  .port { font-family: var(--vscode-editor-font-family, monospace); color: var(--vscode-charts-blue, #3794ff); }
  .banner {
    margin-bottom: 10px; padding: 8px 11px; border-radius: 7px;
    border: 1px solid var(--vscode-inputValidation-errorBorder, #be1100);
    background: var(--vscode-inputValidation-errorBackground, rgba(190,17,0,.12));
  }
  .banner strong { color: var(--vscode-errorForeground, #f14c4c); }
</style>
</head>
<body>
<div class="chrome">
  <header class="topbar">
    <div class="identity">
      <span class="dot" id="dot"></span>
      <span class="title" id="chip">IC10</span>
      <span class="meta">
        <span class="pill" id="prog" style="display:none"></span>
        <span class="line" id="line"></span>
      </span>
    </div>
    <div class="controls">
      <button id="pause" title="${t('Pause or resume the game', '暂停或继续游戏')}">${t('Pause', '暂停')}</button>
      <button id="step" title="${t('Step one tick', '单步一个 tick')}">${t('Step', '步进')}</button>
      <button id="stepins" title="${t('Step one instruction', '单步一条指令')}">${t('Ins', '指令')}</button>
      <button id="run" title="${t('Run ticks', '运行若干 tick')}">${t('Run', '运行')}</button>
      <button id="reset" title="${t('Reset chip', '重置芯片')}">${t('Reset', '重置')}</button>
      <span class="sep"></span>
      <button id="watch" title="${t('Toggle live updates', '切换实时刷新')}">${t('Watch', '实时')}</button>
      <button id="refresh" title="${t('Refresh now', '立即刷新')}">${t('Refresh', '刷新')}</button>
    </div>
  </header>
  <nav class="tabs">
    <button class="tab active" data-tab="overview">${t('Overview', '概览')}</button>
    <button class="tab" data-tab="devices">${t('Devices', '设备')} <span class="count" id="devCount">0</span></button>
    <button class="tab" data-tab="network">${t('Network', '网络')} <span class="count" id="netCount">0</span></button>
    <span class="tabspacer"></span>
    <input id="filter" type="search" placeholder="${t('Filter signals…', '筛选信号…')}" />
  </nav>
</div>
<main id="main"><p class="empty">${t('Not connected.', '未连接。')}</p></main>
<script nonce="${nonce}">
  const vscode = acquireVsCodeApi();
  const L = ${JSON.stringify(i18n)};
  let prev = {};
  let prefabs = {};
  let filter = '';
  let lastMsg = null;
  let activeTab = 'overview';
  const POKE_HINT = ${JSON.stringify(t('click to change the value', '点击修改该值'))};
  const TRACK_HINT = ${JSON.stringify(t('track in game (HUD compass)', '游戏中追踪（罗盘 HUD）'))};
  const TRACK_ICON = ${JSON.stringify('📍')};
  document.getElementById('filter').addEventListener('input', (e) => {
    filter = (e.target.value || '').trim().toLowerCase();
    if (lastMsg) render(lastMsg);
  });
  document.getElementById('refresh').addEventListener('click', () => vscode.postMessage({ type: 'refresh' }));
  document.getElementById('watch').addEventListener('click', () => vscode.postMessage({ type: 'watch' }));
  document.getElementById('pause').addEventListener('click', () => vscode.postMessage({ type: 'pause' }));
  document.getElementById('step').addEventListener('click', () => vscode.postMessage({ type: 'step' }));
  document.getElementById('stepins').addEventListener('click', () => vscode.postMessage({ type: 'stepIns' }));
  document.getElementById('run').addEventListener('click', () => vscode.postMessage({ type: 'run' }));
  document.getElementById('reset').addEventListener('click', () => vscode.postMessage({ type: 'reset' }));
  document.querySelectorAll('.tab').forEach((el) => {
    el.addEventListener('click', () => {
      activeTab = el.getAttribute('data-tab') || 'overview';
      document.querySelectorAll('.tab').forEach((t) => t.classList.toggle('active', t === el));
      document.getElementById('filter').placeholder = activeTab === 'overview' ? L.filterOverview : L.filterHint;
      if (lastMsg) render(lastMsg);
    });
  });
  const openMap = {};
  document.addEventListener('click', (e) => {
    const el = e.target;
    const trk = el && el.closest ? el.closest('.trackdev') : null;
    if (trk) {
      vscode.postMessage({ type: 'track', id: Number(trk.getAttribute('data-id')), label: trk.getAttribute('data-label') || '' });
      e.stopPropagation();
      return;
    }
    const act = el && el.closest ? el.closest('[data-action]') : null;
    if (act) {
      vscode.postMessage({ type: act.getAttribute('data-action') });
      return;
    }
    const poke = el && el.closest ? el.closest('.poke') : null;
    if (poke) {
      const stk = poke.getAttribute('data-stack');
      vscode.postMessage({
        type: 'setValue',
        reg: poke.getAttribute('data-reg') || undefined,
        stack: stk !== null && stk !== undefined ? Number(stk) : undefined,
      });
      return;
    }
    const h = el && el.closest ? el.closest('.hashlabel') : null;
    if (h) {
      vscode.postMessage({ type: 'copyHash', name: h.getAttribute('data-name') });
      return;
    }
    const p = el && el.closest ? el.closest('.pulse') : null;
    if (p) {
      const row = p.closest('tr.logicrow');
      if (row) vscode.postMessage({ type: 'pulse', port: row.getAttribute('data-port'), id: row.getAttribute('data-id'), conn: row.getAttribute('data-conn'), slot: row.getAttribute('data-slot'), logic: row.getAttribute('data-logic') });
      return;
    }
    const r = el && el.closest ? el.closest('tr.logicrow') : null;
    if (r) {
      vscode.postMessage({ type: 'setDevice', port: r.getAttribute('data-port'), id: r.getAttribute('data-id'), conn: r.getAttribute('data-conn'), slot: r.getAttribute('data-slot'), logic: r.getAttribute('data-logic'), value: r.getAttribute('data-value') });
      return;
    }
    const s = el && el.closest ? el.closest('summary') : null;
    if (!s) return;
    const det = s.parentElement;
    if (!det || det.tagName !== 'DETAILS') return;
    const key = det.getAttribute('data-key');
    if (key) setTimeout(() => { openMap[key] = det.open; }, 0);
  });
  window.addEventListener('message', (e) => {
    const m = e.data;
    if (!m || m.type !== 'state') return;
    render(m);
  });
  function num(v) {
    if (v === null || v === undefined) return '–';
    if (Number.isInteger(v)) return String(v);
    return String(Number(v.toPrecision(10)));
  }
  function esc(s) {
    return String(s).replace(/[&<>"']/g, (c) => ({ '&': '&amp;', '<': '&lt;', '>': '&gt;', '"': '&quot;', "'": '&#39;' }[c]));
  }
  const HASH_LOGIC = /^(PrefabHash|NameHash|OccupantHash)$/;
  function hashTag(logic, v) {
    if (!HASH_LOGIC.test(logic)) return '';
    const n = Number(v);
    if (!isFinite(n)) return '';
    const e = prefabs[(n >>> 0).toString()];
    if (!e) return '';
    const tip = e.title ? ' title="' + esc(e.title) + '"' : '';
    return ' <span class="muted hashlabel" data-name="' + esc(e.name) + '"' + tip + '>' + esc(e.name) + '</span>';
  }
  function trackBtn(id, label) {
    if (id === undefined || id === null || id === '') return '';
    return ' <button class="trackdev" data-id="' + esc(id) + '" data-label="' + esc(label || '') +
      '" title="' + esc(TRACK_HINT) + '">' + TRACK_ICON + '</button>';
  }
  function devMatches(d, f) {
    const hay = [d.id, d.port, d.binding, d.name, d.prefab].filter(Boolean).join(' ').toLowerCase();
    if (hay.indexOf(f) >= 0) return true;
    for (const k of Object.keys(d.logic || {})) if (k.toLowerCase().indexOf(f) >= 0) return true;
    return false;
  }
  function devSortKey(d) {
    const id = d.id === undefined || d.id === null ? '' : String(d.id).padStart(12, '0');
    return ((d.name || d.prefab || '') + '\u0000' + id).toLowerCase();
  }
  function cell(k, v, special) {
    const changed = prev[k] !== undefined && prev[k] !== v;
    const stk = /^\\[(\\d+)\\]$/.exec(k);
    const poke = stk ? ' data-stack="' + stk[1] + '"' : ' data-reg="' + esc(k) + '"';
    return '<div class="cell poke' + (special ? ' special' : '') + (changed ? ' changed' : '') + '"' + poke +
      ' title="' + esc(POKE_HINT) + '">' +
      '<span class="k">' + k + '</span><span class="v">' + num(v) + '</span></div>';
  }
  function filtering(parts) {
    if (!filter) return true;
    return parts.join(' ').toLowerCase().indexOf(filter) >= 0;
  }
  function deviceCard(d, net) {
    const keys = Object.keys(d.logic || {}).sort();
    const did = d.id !== undefined ? d.id : (d.port || d.name || d.prefab || '');
    const key = (net ? 'net:' : 'dev:') + did;
    const present = d.present !== false;
    if (!present || !keys.length) {
      return '<div class="dev empty"><span class="port">' + esc(d.port || did) + '</span>' +
        (d.binding ? ' <span class="muted">' + esc(d.binding) + '</span>' : '') +
        ' <span class="muted">' + esc(L.empty) + '</span></div>';
    }
    const desc = d.name || d.prefab || '';
    const slotCount = d.slots && d.slots.length ? d.slots.length : 0;
    const chanCount = d.channels && d.channels.length ? d.channels.length : 0;
    const head = (net ? '<span class="port">' + esc(did) + '</span> ' + esc(d.name || '') + ' <span class="muted">' + esc(d.prefab || '') + '</span>'
      : '<span class="port">' + esc(d.port) + '</span>' + (d.binding ? ' <span class="muted">' + esc(d.binding) + '</span>' : '') + ' <span class="muted">' + esc(desc) + '</span>');
    let html = '<details class="dev"' + (openMap[key] ? ' open' : '') + ' data-key="' + key + '"><summary>' + head +
      ' <span class="pill">' + keys.length + ' ' + esc(L.logic) +
      (slotCount ? ' · ' + slotCount + ' ' + esc(L.slots) : '') +
      (chanCount ? ' · ' + chanCount + ' ' + esc(L.ports) : '') +
      '</span>' + trackBtn(d.id, desc || d.port || '') + '</summary><table>';
    const rowAttrs = net
      ? ' data-id="' + esc(did) + '"'
      : ' data-port="' + esc(d.port) + '"';
    for (const k of keys) {
      const fullKey = net ? 'net:' + did + '.' + k : d.port + '.' + k;
      const changed = prev[fullKey] !== undefined && prev[fullKey] !== d.logic[k];
      nextKey(fullKey, d.logic[k]);
      html += '<tr class="logicrow' + (changed ? ' changed' : '') + '" ' + rowAttrs + ' data-logic="' + esc(k) + '" data-value="' + num(d.logic[k]) +
        '" title="' + esc(L.setHint || '') + '"><td>' + esc(k) + '</td><td class="num">' + num(d.logic[k]) + hashTag(k, d.logic[k]) +
        '</td><td class="act"><button class="pulse" title="0 → 1">⚡</button></td></tr>';
    }
    html += '</table>';
    if (chanCount) {
      for (const cn of d.channels) {
        const vals = cn.channels || [];
        const ckey = (net ? 'netchan:' : 'chan:') + did + ':' + cn.port;
        html += '<details class="chans"' + (openMap[ckey] ? ' open' : '') + ' data-key="' + ckey +
          '"><summary>' + esc(L.channels) + ' <span class="pill">' + cn.port + (cn.net !== undefined ? ' · net ' + cn.net : '') + ' · ' + vals.length + '</span></summary><table>';
        for (let i = 0; i < vals.length; i++) {
          const k = 'Channel' + i;
          const connAttr = net ? ' data-id="' + esc(did) + '" data-conn="' + cn.port + '"' : ' data-port="' + esc(d.port) + ':' + cn.port + '"';
          const fullKey = (net ? 'net:' + did + ':' + cn.port : d.port + ':' + cn.port) + '.' + k;
          const changed = prev[fullKey] !== undefined && prev[fullKey] !== vals[i];
          nextKey(fullKey, vals[i]);
          html += '<tr class="logicrow chanrow' + (changed ? ' changed' : '') + '"' + connAttr + ' data-logic="' + k +
            '" data-value="' + num(vals[i]) + '" title="' + esc(L.setHint || '') + '"><td>' + k +
            '</td><td class="num">' + num(vals[i]) +
            '</td><td class="act"><button class="pulse" title="0 → 1">⚡</button></td></tr>';
        }
        html += '</table></details>';
      }
    }
    if (d.probe && Object.keys(d.probe).length) {
      html += '<table class="probe">';
      for (const pk of Object.keys(d.probe)) {
        html += '<tr><td class="muted">' + esc(pk) + '</td><td class="num">' + esc(d.probe[pk]) + '</td></tr>';
      }
      html += '</table>';
    }
    if (slotCount) {
      const skey = (net ? 'netslots:' : 'slots:') + (net ? did : d.port);
      html += '<details class="slots"' + (openMap[skey] ? ' open' : '') + ' data-key="' + skey +
        '"><summary>' + esc(L.slots) + ' <span class="pill">' + slotCount + '</span></summary>';
      for (const s of d.slots) {
        const lk = Object.keys(s.logic || {}).sort();
        const bits = [];
        if (s.logic && s.logic.Occupied !== undefined) bits.push('Occupied=' + num(s.logic.Occupied));
        if (s.logic && s.logic.Quantity !== undefined) bits.push('Quantity=' + num(s.logic.Quantity));
        if (s.logic && s.logic.Class !== undefined) bits.push('Class=' + num(s.logic.Class));
        const skey2 = (net ? 'netslot:' : 'slot:') + (net ? did : d.port) + ':' + s.index;
        html += '<details class="slot"' + (openMap[skey2] ? ' open' : '') + ' data-key="' + skey2 +
          '"><summary>slot ' + s.index + (bits.length ? ' <span class="muted">' + bits.join('  ') + '</span>' : '') + '</summary><table>';
        for (const k of lk) {
          html += '<tr><td>' + esc(k) + '</td><td class="num">' + num(s.logic[k]) + hashTag(k, s.logic[k]) + '</td></tr>';
        }
        html += '</table></details>';
      }
      html += '</details>';
    }
    html += '</details>';
    return html;
  }
  let next = {};
  function nextKey(k, v) { next[k] = v; }
  function render(m) {
    const st = m.state;
    lastMsg = m;
    if (m.prefabs) prefabs = m.prefabs;
    document.getElementById('dot').className = 'dot' + (m.connected ? ' on' : '');
    document.getElementById('watch').className = m.watching ? 'active' : '';
    const pauseBtn = document.getElementById('pause');
    if (pauseBtn) {
      const paused = !!(st && st.paused);
      pauseBtn.textContent = paused ? L.resume : L.pause;
      pauseBtn.className = paused ? 'active' : '';
    }
    const runBtn = document.getElementById('run');
    if (runBtn && m.runTicks) runBtn.textContent = L.run + ' ' + m.runTicks;
    const main = document.getElementById('main');
    const devCount = st && st.devices ? st.devices.length : 0;
    const netCount = m.netDevices ? m.netDevices.length : 0;
    document.getElementById('devCount').textContent = String(devCount);
    document.getElementById('netCount').textContent = String(netCount);
    if (!st || !st.chip) {
      document.getElementById('chip').textContent = 'IC10';
      document.getElementById('line').textContent = '';
      document.getElementById('prog').style.display = 'none';
      main.innerHTML = '<div class="empty-state">' + esc(m.connected ? L.noChip : L.notConnected) + '</div>';
      return;
    }
    const chip = st.chip;
    const chipName = chip.name || chip.prefab || ('chip#' + chip.index);
    const chipEl = document.getElementById('chip');
    chipEl.textContent = chipName;
    chipEl.title = chipName;
    const prog = document.getElementById('prog');
    if (st.program) { prog.style.display = ''; prog.textContent = st.program.lines + ' ' + L.lines; }
    else prog.style.display = 'none';
    document.getElementById('line').textContent = st.line !== undefined ? L.line + ' ' + (Number(st.line) + 1) : '';

    next = {};
    let html = '';
    if (st.errors && (st.errors.code || st.errors.compilation)) {
      html += '<div class="banner"><strong>' + esc(L.error) + '</strong> ' + esc(st.errors.code || '') +
        (st.errors.line ? ' · line ' + Number(st.errors.line) : '') + '</div>';
    }
    if (activeTab === 'overview') {
      if (m.watch && m.watch.length) {
        html += '<section class="card"><h2>' + esc(L.watch) + ' <span class="pill">' + m.watch.length + '</span></h2><table class="watch">';
        let rows = 0;
        for (const w of m.watch) {
          if (!filtering([w.name, w.value, w.reg, w.type || ''])) continue;
          const key = 'w:' + w.name;
          const changed = prev[key] !== undefined && prev[key] !== w.value;
          next[key] = w.value;
          const poke = w.reg ? ' data-reg="' + esc(w.reg) + '"' : '';
          html += '<tr class="watchrow' + (poke ? ' poke' : '') + (changed ? ' changed' : '') + '"' + poke +
            (poke ? ' title="' + esc(POKE_HINT) + '"' : '') + '><td>' + esc(w.name) +
            '</td><td class="num">' + num(w.value) + '</td><td class="muted">' + esc(w.reg) +
            (w.type ? ' · ' + esc(w.type) : '') + '</td></tr>';
          rows++;
        }
        if (!rows) html += '<tr><td colspan="3" class="empty">' + esc(L.noMatch) + '</td></tr>';
        html += '</table></section>';
      } else if (filter) {
        html += '<p class="empty">' + esc(L.noWatch) + '</p>';
      }
      if (st.registers) {
        const order = ['r0','r1','r2','r3','r4','r5','r6','r7','r8','r9','r10','r11','r12','r13','r14','r15','ra','sp'];
        let cells = '';
        for (const k of order) if (k in st.registers) {
          if (!filtering([k, st.registers[k]])) continue;
          next[k] = st.registers[k];
          cells += cell(k, st.registers[k], k === 'sp' || k === 'ra');
        }
        if (cells) html += '<section class="card"><h2>' + esc(L.registers) + '</h2><div class="grid">' + cells + '</div></section>';
      }
      if (st.stack) {
        const sp = st.stack.sp || 0;
        const vals = st.stack.values || {};
        const keys = Object.keys(vals).map(Number).sort((a, b) => a - b);
        let cells = '';
        for (const i of keys) {
          const v = vals[String(i)];
          if (!filtering(['[' + i + ']', v])) continue;
          next['[' + i + ']'] = v;
          cells += cell('[' + i + ']', v, i === sp);
        }
        if (cells) {
          html += '<details class="card"' + (openMap['stack'] ? ' open' : '') + ' data-key="stack"><summary>' +
            esc(L.stack) + ' <span class="pill">sp ' + sp + ' / ' + (st.stack.size || keys.length || '?') + '</span></summary>' +
            '<div class="grid" style="margin-top:8px">' + cells + '</div></details>';
        }
      }
    } else if (activeTab === 'devices') {
      const list = st.devices || [];
      const devs = filter ? list.filter((d) => devMatches(d, filter)) : list;
      html += '<div class="toolbar"><span class="muted">' + devs.length + ' / ' + list.length + '</span><span class="grow"></span>' +
        '<button data-action="devices">' + esc(L.findDevices) + '</button>' +
        '<button data-action="queryIds">' + esc(L.lookupIds) + '</button></div>';
      if (!list.length) html += '<div class="empty-state">' + esc(L.noDevices) + '</div>';
      else if (!devs.length) html += '<p class="empty">' + esc(L.noMatch) + '</p>';
      else for (const d of devs) html += deviceCard(d, false);
    } else {
      const list = (m.netDevices || []).slice().sort((a, b) => (devSortKey(a) < devSortKey(b) ? -1 : devSortKey(a) > devSortKey(b) ? 1 : 0));
      const nds = filter ? list.filter((d) => devMatches(d, filter)) : list;
      html += '<div class="toolbar"><span class="muted">' + nds.length + ' / ' + list.length + '</span><span class="grow"></span>' +
        '<button data-action="devices">' + esc(L.findDevices) + '</button>' +
        '<button data-action="queryIds">' + esc(L.lookupIds) + '</button></div>';
      if (!list.length) html += '<div class="empty-state">' + esc(L.noNetwork) + '</div>';
      else if (!nds.length) html += '<p class="empty">' + esc(L.noMatch) + '</p>';
      else for (const d of nds) html += deviceCard(d, true);
    }
    prev = next;
    main.innerHTML = html;
  }
  vscode.postMessage({ type: 'refresh' });
</script>
</body>
</html>`;
    }

    showReport(file, report) {
        const nonce = String(Date.now()) + Math.random().toString(36).slice(2);
        const rows = (report.cases || [])
            .map((c) => {
                const ok = c.passed;
                const detail = c.error
                    ? escapeHtml(c.error)
                    : (c.failures || [])
                          .map((f) => `${escapeHtml(f.key)}: want ${escapeHtml(String(f.want))}, got ${escapeHtml(String(f.got))}`)
                          .join('<br>');
                return `<tr class="${ok ? 'ok' : 'bad'}"><td>${ok ? '✓' : '✗'}</td><td>${escapeHtml(c.name || '')}</td><td>${detail}</td></tr>`;
            })
            .join('');
        const summary = `${report.passed || 0} passed, ${report.failed || 0} failed`;
        const html = `<!DOCTYPE html>
<html><head><meta charset="UTF-8">
<meta http-equiv="Content-Security-Policy" content="default-src 'none'; style-src 'unsafe-inline';">
<style>
  body { font-family: var(--vscode-font-family); color: var(--vscode-foreground); padding: 16px; }
  h1 { font-size: 15px; }
  table { border-collapse: collapse; width: 100%; }
  th, td { text-align: left; padding: 5px 9px; border-bottom: 1px solid var(--vscode-editorWidget-border, rgba(128,128,128,.3)); vertical-align: top; }
  th { color: var(--vscode-descriptionForeground); font-weight: 500; }
  tr.ok td:first-child { color: var(--vscode-testing-iconPassed, #3fb950); }
  tr.bad td:first-child { color: var(--vscode-testing-iconFailed, #f14c4c); }
  code { font-family: var(--vscode-editor-font-family, monospace); }
</style></head>
<body>
<h1>${escapeHtml(path.basename(file))} — ${escapeHtml(summary)}</h1>
<table><thead><tr><th></th><th>case</th><th>detail</th></tr></thead><tbody>${rows}</tbody></table>
</body></html>`;
        if (this.report) {
            this.report.dispose();
        }
        this.report = vscode.window.createWebviewPanel('icg.benchReport', t('IC10 Testbench Report', 'IC10 测试台报告'), vscode.ViewColumn.Beside, {});
        this.report.webview.html = html;
        this.report.onDidDispose(() => {
            this.report = undefined;
        });
    }
}

function escapeHtml(s) {
    return String(s).replace(/[&<>"']/g, (c) => ({ '&': '&amp;', '<': '&lt;', '>': '&gt;', '"': '&quot;', "'": '&#39;' }[c]));
}

module.exports = { Bench, programDataForChip };
