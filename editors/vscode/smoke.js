// Smoke test for the extension: loads extension.js with a mocked `vscode` and
// runs activate(), so constructor/registration errors are caught without VSCode.
//
//   node editors/vscode/smoke.js
const Module = require('module');
const path = require('path');
const fs = require('fs');
const os = require('os');

function disposable() {
    return { dispose() {} };
}

const noop = () => {};

// Commands the extension registers; a missing one fails the smoke test.
const registeredCommands = [];
const registeredProviders = {};
const configValues = {};

const mock = {
    StatusBarAlignment: { Left: 1, Right: 2 },
    OverviewRulerLane: { Left: 1, Center: 2, Right: 3, Full: 4 },
    window: {
        createOutputChannel: () => ({ appendLine: noop, append: noop, show: noop, dispose: noop }),
        createStatusBarItem: () => ({ show: noop, hide: noop, dispose: noop }),
        createTextEditorDecorationType: () => disposable(),
        visibleTextEditors: [],
        registerTreeDataProvider: () => disposable(),
        createWebviewPanel: () => ({
            reveal: noop,
            dispose: noop,
            webview: {
                html: '',
                cspSource: 'vscode-webview://test',
                postMessage: () => Promise.resolve(true),
                onDidReceiveMessage: disposable,
            },
            onDidDispose: disposable,
        }),
        showOpenDialog: () => Promise.resolve([]),
        showInputBox: () => Promise.resolve(undefined),
        showQuickPick: () => Promise.resolve(undefined),
        onDidChangeActiveTextEditor: disposable,
        activeTextEditor: undefined,
        showWarningMessage: () => Promise.resolve(undefined),
        showErrorMessage: () => Promise.resolve(undefined),
        setStatusBarMessage: () => disposable(),
        showTextDocument: () => Promise.resolve({}),
    },
    languages: {
        createDiagnosticCollection: () => ({ set: noop, delete: noop, clear: noop, dispose: noop }),
        registerCompletionItemProvider: (...args) => {
            registeredProviders.completion = args;
            return disposable();
        },
        registerDocumentFormattingEditProvider: disposable,
        registerHoverProvider: disposable,
        registerDefinitionProvider: disposable,
        registerDocumentSymbolProvider: disposable,
        registerFoldingRangeProvider: disposable,
        registerReferenceProvider: disposable,
        registerRenameProvider: disposable,
        registerDocumentHighlightProvider: disposable,
        registerSelectionRangeProvider: disposable,
        registerWorkspaceSymbolProvider: disposable,
        registerCodeLensProvider: disposable,
        registerDocumentLinkProvider: disposable,
        registerSignatureHelpProvider: disposable,
        registerCodeActionsProvider: disposable,
        registerInlayHintsProvider: disposable,
        registerColorProvider: disposable,
        registerDocumentSemanticTokensProvider: disposable,
    },
    workspace: {
        onDidOpenTextDocument: disposable,
        onDidChangeTextDocument: disposable,
        onDidCloseTextDocument: disposable,
        onDidSaveTextDocument: disposable,
        onDidChangeConfiguration: disposable,
        getConfiguration: () => ({
            get: (k, def) => {
                if (Object.prototype.hasOwnProperty.call(configValues, k)) return configValues[k];
                if (k === 'bench.autoConnect') return false;
                return def;
            },
            inspect: (k) => {
                if (k === 'userStack') return { defaultValue: 128 };
                return undefined;
            },
        }),
        createFileSystemWatcher: () => ({
            onDidChange: disposable,
            onDidCreate: disposable,
            onDidDelete: disposable,
            dispose: noop,
        }),
        workspaceFolders: [],
        textDocuments: [],
        openTextDocument: () => Promise.resolve({}),
    },
    commands: {
        registerCommand: (name) => {
            registeredCommands.push(name);
            return disposable();
        },
        executeCommand: noop,
    },
    env: { language: 'zh-cn', clipboard: { writeText: () => Promise.resolve() } },
    Uri: { parse: (s) => s, file: (s) => s },
    Range: class {},
    Position: class {},
    Selection: class {},
    CompletionItem: class {},
    MarkdownString: class {},
    Hover: class {},
    Location: class {},
    DocumentSymbol: class {},
    FoldingRange: class {},
    FoldingRangeKind: { Region: 1 },
    SignatureHelp: class {
        constructor() {
            this.signatures = [];
            this.activeSignature = 0;
            this.activeParameter = 0;
        }
    },
    SignatureInformation: class {
        constructor(label, documentation) {
            this.label = label;
            this.documentation = documentation;
            this.parameters = [];
        }
    },
    ParameterInformation: class {
        constructor(label, documentation) {
            this.label = label;
            this.documentation = documentation;
        }
    },
    CodeAction: class {},
    CodeActionKind: { QuickFix: 'quickfix' },
    WorkspaceEdit: class {
        constructor() {
            this.ops = [];
        }
        replace(uri, range, newText) {
            this.ops.push({ type: 'replace', uri, range, newText });
        }
        createFile(uri, options) {
            this.ops.push({ type: 'createFile', uri, options });
        }
        renameFile(oldUri, newUri, options) {
            this.ops.push({ type: 'renameFile', oldUri, newUri, options });
        }
        deleteFile(uri, options) {
            this.ops.push({ type: 'deleteFile', uri, options });
        }
    },
    InlayHint: class {},
    Color: class {},
    ColorInformation: class {},
    ColorPresentation: class {},
    DiagnosticRelatedInformation: class {},
    SemanticTokens: class {},
    SemanticTokensLegend: class {},
    Diagnostic: class {},
    DiagnosticSeverity: { Error: 1, Warning: 2, Information: 3 },
    ViewColumn: { Active: 1, Beside: 2 },
    TextEditorRevealType: { InCenter: 1 },
    TreeItemCollapsibleState: { None: 0, Collapsed: 1, Expanded: 2 },
    TreeItem: class {
        constructor(label, collapsibleState) {
            this.label = label;
            this.collapsibleState = collapsibleState;
        }
    },
    ThemeIcon: class {
        constructor(id, color) {
            this.id = id;
            this.color = color;
        }
    },
    ThemeColor: class {
        constructor(id) {
            this.id = id;
        }
    },
    EventEmitter: class {
        constructor() {
            this.event = () => disposable();
        }
        fire() {}
    },
};

const spawnedProcs = [];
function makeFakeProc() {
    const handlers = {};
    return {
        stdin: { writable: true, write: noop, end: noop },
        stdout: { on: noop },
        stderr: { on: noop },
        handlers,
        on(event, cb) {
            (handlers[event] = handlers[event] || []).push(cb);
        },
        emit(event, ...args) {
            for (const cb of handlers[event] || []) cb(...args);
        },
        kill: noop,
    };
}

const originalLoad = Module._load;
Module._load = function (request, parent, isMain) {
    if (request === 'vscode') return mock;
    if (request === 'child_process') {
        return {
            spawn: (cmd, args, opts) => {
                const proc = makeFakeProc();
                spawnedProcs.push({ cmd, args, opts, proc });
                return proc;
            },
            execFile: noop,
        };
    }
    return originalLoad.call(this, request, parent, isMain);
};

const ext = require(path.join(__dirname, 'extension.js'));
const ctx = { subscriptions: [], workspaceState: { get: () => undefined, update: () => Promise.resolve() }, asAbsolutePath: (p) => p };
ext.activate(ctx);

// Panel HTML builders must render sample payloads without throwing.
const { Bench, programDataForChip } = require(path.join(__dirname, 'bench.js'));
const bench = new Bench({ output: { appendLine: noop }, execCli: noop, config: () => ({}), buildFlags: () => [], activeICG: () => undefined, activeProgram: () => undefined });
const compare = bench.compareHtml();
if (!compare.includes('id="cols"') || !compare.includes('id="diffOnly"') || !compare.includes('spbar') || !compare.includes('acquireVsCodeApi')) {
    console.error('compareHtml is missing its render target/script');
    process.exit(1);
}
const ports = bench.portsHtml({
    chip: { name: 'A' },
    lookups: [{ deviceIndex: 0, networkIndex: 0, name: 'Battery', prefab: 'Battery_Wireless_cell', logic: { Setting: 1 } }],
});
if (!ports.includes('Battery_Wireless_cell') || !ports.includes('d0')) {
    console.error('portsHtml did not render the lookup row');
    process.exit(1);
}
const writes = bench.writesHtml(
    { writes: [{ seq: 1, device: 'Battery', logic: 'On', slot: -1, value: 1 }] },
    { 'Battery|On|-1': 0 }
);
if (!writes.includes('Battery') || !writes.includes('On') || !writes.includes('class="changed"')) {
    console.error('writesHtml did not render the write row / baseline diff');
    process.exit(1);
}
// panelHtml evaluates every template interpolation, so generating it catches a
// broken ${...} even though the watch/register rows are built later in the
// webview. The poke plumbing ("run to cursor"/"change value") must be present.
bench.panel = { webview: { cspSource: 'vscode-webview://test' } };
const panel = bench.panelHtml();
bench.panel = undefined;

// The chip-state panel's search box must find a device by ReferenceId and order
// the network list by name. Run the helpers straight out of the generated script
// (they live in the webview template, so nothing else exercises them).
function panelFn(src, name) {
    const start = src.indexOf('function ' + name + '(');
    if (start < 0) throw new Error('panel script is missing ' + name);
    let depth = 0;
    for (let i = src.indexOf('{', start); i < src.length; i++) {
        if (src[i] === '{') depth++;
        else if (src[i] === '}' && --depth === 0) return src.slice(start, i + 1);
    }
    throw new Error('unterminated ' + name);
}
const helpers = new Function(
    panelFn(panel, 'devMatches') + '\n' + panelFn(panel, 'devSortKey') +
    '\nreturn { devMatches: devMatches, devSortKey: devSortKey };'
)();
const devs = [
    { id: 1725919, name: '', prefab: 'StructureDiode' },
    { id: 1550107, name: 'Interior Door 01 - Main Airlock 01', prefab: 'StructureAirlockWide' },
    { id: 1554176, name: 'Gas Sensor 01 - Main Airlock 01', prefab: 'StructureGasSensor' },
];
if (!helpers.devMatches(devs[1], '1550107')) {
    console.error('the panel filter must match a ReferenceId');
    process.exit(1);
}
if (helpers.devMatches(devs[0], 'interior')) {
    console.error('the panel filter matched an unrelated device');
    process.exit(1);
}
if (!helpers.devMatches(devs[2], 'gassensor')) {
    console.error('the panel filter must match the prefab');
    process.exit(1);
}
const ordered = devs
    .slice()
    .sort((a, b) => {
        const ka = helpers.devSortKey(a);
        const kb = helpers.devSortKey(b);
        return ka < kb ? -1 : ka > kb ? 1 : 0;
    })
    .map((d) => d.id)
    .join(',');
if (ordered !== '1554176,1550107,1725919') {
    console.error('network devices should sort by name then id, got ' + ordered);
    process.exit(1);
}

// Every device row in the panel offers a track button -- but only when the mod
// gave the entry a ReferenceId (an older mod's port devices have none).
const trackBtn = new Function(
    'const TRACK_HINT = "hint"; const TRACK_ICON = "T";\n' +
    panelFn(panel, 'esc') + '\n' + panelFn(panel, 'trackBtn') +
    '\nreturn trackBtn;'
)();
const btn = trackBtn(1550107, 'Interior Door 01');
if (!btn.includes('class="trackdev"') || !btn.includes('data-id="1550107"') || !btn.includes('data-label="Interior Door 01"')) {
    console.error('the panel track button is missing its target: ' + btn);
    process.exit(1);
}
if (trackBtn(undefined, 'x') !== '') {
    console.error('an id-less device must not get a track button');
    process.exit(1);
}
if (!panel.includes('acquireVsCodeApi') || !panel.includes('POKE_HINT') || !panel.includes('setValue')) {
    console.error('panelHtml is missing the poke plumbing');
    process.exit(1);
}
// The webview script must also parse cleanly (template interpolation bugs often
// only show up inside the embedded script).
const scriptMatch = /<script nonce="[^"]+">([\s\S]*?)<\/script>/.exec(panel);
if (!scriptMatch) {
    console.error('panelHtml has no webview script');
    process.exit(1);
}
try {
    new Function(scriptMatch[1]);
} catch (err) {
    console.error('panel webview script has a syntax error: ' + err.message);
    process.exit(1);
}
// runtimeLine is runLine's inverse: the first IC10 line for the source line,
// else the first one after it (the map is IC10 line -> source line, 1-based).
bench.programMap = { uri: 'file://t.icg', map: [0, 1, 2, 2, 3] };
const doc = { uri: { toString: () => 'file://t.icg' }, languageId: 'icg', lineCount: 10 };
if (bench.runtimeLine(doc, 2) !== 1 || bench.runtimeLine(doc, 3) !== 3 || bench.runtimeLine(doc, 9) !== null) {
    console.error('runtimeLine mapping wrong: ' + [bench.runtimeLine(doc, 2), bench.runtimeLine(doc, 3), bench.runtimeLine(doc, 9)]);
    process.exit(1);
}
bench.programMap = undefined;

const chunks = bench.buildStackLoader([[0, 1], [5, 2.5], [509, 79464601]], 'get', 2);if (chunks.length !== 2 || !chunks[0].startsWith('put db 0 1') || !chunks[1].includes('put db 509 79464601')) {
    console.error('buildStackLoader chunking/format wrong: ' + JSON.stringify(chunks));
    process.exit(1);
}
if (bench.buildStackLoader([[3, 0]], 'stack', 0)[0].trim() !== 'poke 3 0') {
    console.error('buildStackLoader did not use poke for stack access');
    process.exit(1);
}

// The connected tree node must use a Command object: a bare string made VSCode
// read command "undefined" and fail with "command 'undefined' not found".
bench.register(ctx);
bench.conn = {}; // pretend connected
bench.chips = [];
const roots = bench.tree.getChildren(undefined);
const connItem = roots[0];
if (!connItem.command || typeof connItem.command !== 'object' || typeof connItem.command.command !== 'string') {
    console.error('connection tree item must set a Command object, got: ' + JSON.stringify(connItem.command));
    process.exit(1);
}

// scoreNote renders the per-tick numbers (and the grade) for the push message.
// locale-independent: the mock runs zh-cn, and both wordings contain these.
const sn = bench.scoreNote({ tick: { cost: 29, limit: 128, ticksPerRound: 1 }, score: { grade: 'A' } });
if (!sn.includes('29/128') || !sn.includes('A') || /round|每轮/.test(sn)) {
    console.error('scoreNote wrong for a one-tick program: ' + sn);
    process.exit(1);
}
const sn2 = bench.scoreNote({ tick: { cost: 129, limit: 128, ticksPerRound: 2 }, score: { grade: 'D' } });
if (!sn2.includes('129/128') || !sn2.includes('2 tick') || !sn2.includes('D')) {
    console.error('scoreNote wrong for an over-budget program: ' + sn2);
    process.exit(1);
}
if (bench.scoreNote(undefined) !== '' || bench.scoreNote({}) !== '') {
    console.error('scoreNote should be empty without a build report');
    process.exit(1);
}

// --- audit regressions --------------------------------------------------

// Completion providers must register the trigger characters VS Code uses to
// re-query after '.', '"' (import paths, hash strings) and '/' (import dirs).
const compArgs = registeredProviders.completion || [];
const triggers = compArgs.slice(2);
for (const ch of ['.', '"', '/']) {
    if (!triggers.includes(ch)) {
        console.error('completion provider is missing trigger character ' + JSON.stringify(ch));
        process.exit(1);
    }
}

// LSP documentChanges (create resource op + text edits) must become
// vscode.WorkspaceEdit calls, with the file creation before the text edit.
const createEdit = ext._test.workspaceEditFromLSP({
    documentChanges: [
        { kind: 'create', uri: 'file:///tmp/nope.icg', options: { overwrite: false } },
        {
            textDocument: { uri: 'file:///tmp/nope.icg', version: null },
            edits: [
                {
                    range: { start: { line: 0, character: 0 }, end: { line: 0, character: 0 } },
                    newText: '// nope.icg\n',
                },
            ],
        },
    ],
});
if (
    !createEdit ||
    !Array.isArray(createEdit.ops) ||
    createEdit.ops.length !== 2 ||
    createEdit.ops[0].type !== 'createFile' ||
    createEdit.ops[0].uri !== 'file:///tmp/nope.icg' ||
    createEdit.ops[1].type !== 'replace' ||
    createEdit.ops[1].newText !== '// nope.icg\n'
) {
    console.error('workspaceEditFromLSP did not translate create + text edit: ' + JSON.stringify(createEdit && createEdit.ops));
    process.exit(1);
}

// Multi-chip Compile to IC10 must keep chip.loaders and share loader extraction
// with the single-chip data block.
const dl = ext._test.dataLoaders;
if (JSON.stringify(dl({ loader: 'L' })) !== '["L"]') {
    console.error('dataLoaders did not read loader');
    process.exit(1);
}
if (JSON.stringify(dl({ loaders: ['A', 'B'], loader: 'X' })) !== '["A","B"]') {
    console.error('dataLoaders did not prefer loaders chunks');
    process.exit(1);
}
const chipData = ext._test.chipDataFor(
    { name: 'b', loaders: ['L1', 'L2'], setup: true },
    { data: { access: 'stack', layout: 'middle', loader: 'chip0', needed: true } }
);
if (
    !chipData.needed ||
    JSON.stringify(chipData.loaders) !== '["L1","L2"]' ||
    chipData.loader !== undefined ||
    chipData.setup !== true ||
    chipData.access !== 'stack' ||
    chipData.layout !== 'middle'
) {
    console.error('chipDataFor dropped chip loaders or access/layout: ' + JSON.stringify(chipData));
    process.exit(1);
}
const chipDataOwn = ext._test.chipDataFor(
    { name: 'c', data: { access: 'get', layout: 'top', start: 3, end: 5, loader: 'own' } },
    { data: { access: 'stack', layout: 'middle' } }
);
if (
    chipDataOwn.access !== 'get' ||
    chipDataOwn.layout !== 'top' ||
    chipDataOwn.start !== 3 ||
    chipDataOwn.end !== 5 ||
    chipDataOwn.loader !== 'own'
) {
    console.error('chipDataFor did not honor a per-chip data block: ' + JSON.stringify(chipDataOwn));
    process.exit(1);
}

// Benchmark multi-chip programData must keep top-level access/layout without
// leaking chip 0's loader into the chosen chip; optional per-chip data wins.
const bd1 = programDataForChip({ data: { access: 'stack', layout: 'middle', loader: 'chip0', needed: true } }, { name: 'b', loaders: [] });
if (bd1.access !== 'stack' || bd1.layout !== 'middle' || bd1.needed || bd1.loader !== undefined) {
    console.error('programDataForChip leaked chip0 loader or lost access/layout: ' + JSON.stringify(bd1));
    process.exit(1);
}
const bd2 = programDataForChip({ data: { access: 'stack', layout: 'middle' } }, { name: 'b', loaders: ['L1', 'L2'], setup: true });
if (!bd2.needed || bd2.access !== 'stack' || bd2.layout !== 'middle' || bd2.loaders.length !== 2) {
    console.error('programDataForChip lost multi-chip loaders/access/layout: ' + JSON.stringify(bd2));
    process.exit(1);
}
const bd3 = programDataForChip(
    { data: { access: 'stack', layout: 'middle' } },
    { name: 'c', data: { access: 'get', layout: 'top', start: 10, end: 12, needed: true, loader: 'own' } }
);
if (bd3.access !== 'get' || bd3.layout !== 'top' || bd3.start !== 10 || bd3.end !== 12 || bd3.loader !== 'own') {
    console.error('programDataForChip ignored per-chip data: ' + JSON.stringify(bd3));
    process.exit(1);
}

// Signature help must carry ParameterInformation labels and activeParameter.
const sh = ext._test.signatureHelpFromLSP({
    signatures: [
        {
            label: 'batch.write(typeHash, logic, value)',
            parameters: [{ label: [11, 19] }, { label: [21, 26] }, { label: [28, 33] }],
        },
    ],
    activeSignature: 0,
    activeParameter: 2,
});
if (
    !sh ||
    sh.activeParameter !== 2 ||
    sh.signatures.length !== 1 ||
    sh.signatures[0].parameters.length !== 3 ||
    JSON.stringify(sh.signatures[0].parameters[0].label) !== '[11,19]' ||
    !(sh.signatures[0].parameters[0] instanceof mock.ParameterInformation)
) {
    console.error('signatureHelpFromLSP did not map parameters');
    process.exit(1);
}

// Language server restart race: an old server's late exit must not clear the
// new process/pending requests, and the old semantic-token provider is dropped.
const raceClient = new ext._test.LspClient();
raceClient.start();
const proc1Entry = spawnedProcs[spawnedProcs.length - 1];
const proc1 = proc1Entry.proc;
raceClient.semanticTokensProvider = { disposed: false, dispose() { this.disposed = true; } };
const oldProvider = raceClient.semanticTokensProvider;
raceClient.restart();
const proc2Entry = spawnedProcs[spawnedProcs.length - 1];
const proc2 = proc2Entry.proc;
if (proc2 === proc1 || !oldProvider.disposed || raceClient.semanticTokensProvider !== undefined) {
    console.error('restart did not replace process or dispose semantic token provider');
    process.exit(1);
}
const pendingBefore = raceClient.pending.size;
proc1.emit('exit', 1);
if (raceClient.proc !== proc2 || raceClient.pending.size !== pendingBefore) {
    console.error('stale server exit cleared the new process or its pending requests');
    process.exit(1);
}
proc2.emit('exit', 0);
if (raceClient.proc !== undefined || raceClient.pending.size !== 0) {
    console.error('current server exit did not clear its process/pending requests');
    process.exit(1);
}
raceClient.dispose();

// Build/run flags must be forwarded consistently to LSP, tick, graph and run.
Object.assign(configValues, {
    stableIns: true,
    autoTable: true,
    jumpTable: true,
    relJump: true,
    legacyById: true,
    fast: true,
    unsafe: true,
    dataLayout: 'middle',
    dataAccess: 'stack',
    maxLines: 200,
    maxBytes: 8192,
    maxLine: 100,
    dynamicStack: true,
    userStack: 64,
    redundantDeviceWrites: true,
    mergeRenamedTails: true,
    extractSetup: true,
    libDirs: ['libs'],
    modPacks: ['pack'],
    runSteps: 25,
    runTrace: true,
    runSet: ['d0.On=1'],
    noCheck: true,
});
const flagClient = new ext._test.LspClient();
const fcfg = flagClient.config();
const hasSeq = (arr, ...seq) => {
    for (let i = 0; i + seq.length <= arr.length; i++) {
        let ok = true;
        for (let j = 0; j < seq.length; j++) if (arr[i + j] !== seq[j]) ok = false;
        if (ok) return true;
    }
    return false;
};
const buildFlags = flagClient.buildFlags(fcfg);
for (const fl of ['--stable-ins', '--auto-table', '--jump-table', '--rel-jump', '--legacy-by-id', '--fast', '--unsafe', '--dynamic-stack', '--redundant-device-writes', '--merge-renamed-tails', '--extract-setup']) {
    if (!buildFlags.includes(fl)) {
        console.error('buildFlags missing ' + fl + ': ' + buildFlags.join(' '));
        process.exit(1);
    }
}
for (const seq of [['--data-layout', 'middle'], ['--data-access', 'stack'], ['--user-stack', '64'], ['--max-lines', '200'], ['--max-bytes', '8192'], ['--max-line', '100'], ['--lib', 'libs']]) {
    if (!hasSeq(buildFlags, ...seq)) {
        console.error('buildFlags missing ' + seq.join(' ') + ': ' + buildFlags.join(' '));
        process.exit(1);
    }
}
const tickFlags = flagClient.tickFlags(fcfg);
if (!hasSeq(tickFlags, '--data-layout', 'middle') || !tickFlags.includes('--unsafe') || !tickFlags.includes('--auto-table') || !hasSeq(tickFlags, '--max-lines', '200') || !hasSeq(tickFlags, '--lib', 'libs')) {
    console.error('tickFlags missing supported flags: ' + tickFlags.join(' '));
    process.exit(1);
}
if (tickFlags.includes('--stable-ins') || tickFlags.includes('--fast') || tickFlags.includes('--extract-setup')) {
    console.error('tickFlags passed flags ic10c tick rejects: ' + tickFlags.join(' '));
    process.exit(1);
}
const graphFlags = flagClient.graphFlags(fcfg);
if (!hasSeq(graphFlags, '--data-layout', 'middle') || !graphFlags.includes('--unsafe') || !graphFlags.includes('--auto-table') || !hasSeq(graphFlags, '--lib', 'libs')) {
    console.error('graphFlags missing supported flags: ' + graphFlags.join(' '));
    process.exit(1);
}
if (graphFlags.includes('--max-lines') || graphFlags.includes('--stable-ins')) {
    console.error('graphFlags passed flags ic10c graph rejects: ' + graphFlags.join(' '));
    process.exit(1);
}
const runFlags = flagClient.runFlags(fcfg);
if (runFlags[0] !== 'run' || !runFlags.includes('--stable-ins') || !runFlags.includes('--extract-setup') || !hasSeq(runFlags, '--steps', '25') || !runFlags.includes('--trace') || !hasSeq(runFlags, '--set', 'd0.On=1') || !hasSeq(runFlags, '--max-lines', '200') || !hasSeq(runFlags, '--lib', 'libs')) {
    console.error('runFlags missing supported flags: ' + runFlags.join(' '));
    process.exit(1);
}
if (runFlags.includes('--data-layout') || runFlags.includes('--unsafe')) {
    console.error('runFlags passed flags ic10c run rejects: ' + runFlags.join(' '));
    process.exit(1);
}
const initOpts = flagClient.initializationOptions();
for (const [k, want] of Object.entries({
    stableIns: true,
    autoTable: true,
    jumpTable: true,
    relJump: true,
    legacyById: true,
    fast: true,
    unsafe: true,
    dataLayout: 'middle',
    dataAccess: 'stack',
    maxLines: 200,
    maxBytes: 8192,
    maxLine: 100,
    dynamicStack: true,
    userStack: 64,
    redundantDeviceWrites: true,
    mergeRenamedTails: true,
    extractSetup: true,
    noCheck: true,
})) {
    if (initOpts[k] !== want) {
        console.error('initializationOptions.' + k + ' = ' + JSON.stringify(initOpts[k]) + ', want ' + JSON.stringify(want));
        process.exit(1);
    }
}
if (!Array.isArray(initOpts.libDirs) || initOpts.libDirs[0] !== 'libs' || !Array.isArray(initOpts.modPacks) || initOpts.modPacks[0] !== 'pack') {
    console.error('initializationOptions missing libDirs/modPacks: ' + JSON.stringify(initOpts));
    process.exit(1);
}
flagClient.dispose();
for (const k of Object.keys(configValues)) delete configValues[k];

// Binary discovery: walk all the way to root and include ~/.local/bin.
if (!ext._test.commonServerPaths().some((p) => p.endsWith(path.join('.local', 'bin', 'ic10c')))) {
    console.error('commonServerPaths is missing ~/.local/bin/ic10c');
    process.exit(1);
}
const upRoot = fs.mkdtempSync(path.join(os.tmpdir(), 'icg-findup-'));
try {
    let deep = upRoot;
    for (let i = 0; i < 12; i++) deep = path.join(deep, 'd' + i);
    fs.mkdirSync(deep, { recursive: true });
    const bin = path.join(upRoot, 'ic10c');
    fs.writeFileSync(bin, '#!/bin/sh\n');
    if (ext._test.findUp(deep) !== bin) {
        console.error('findUp did not walk past 8 levels to the root: ' + ext._test.findUp(deep));
        process.exit(1);
    }
} finally {
    fs.rmSync(upRoot, { recursive: true, force: true });
}

// Manifest cross-checks: every registered command is contributed, activated
// and localized; menus/keybindings reference declared commands.
const pkg = JSON.parse(fs.readFileSync(path.join(__dirname, 'package.json'), 'utf8'));
const nlsEn = JSON.parse(fs.readFileSync(path.join(__dirname, 'package.nls.json'), 'utf8'));
const nlsZh = JSON.parse(fs.readFileSync(path.join(__dirname, 'package.nls.zh-cn.json'), 'utf8'));
const declares = (pkg.contributes && pkg.contributes.commands) || [];
const declared = new Set(declares.map((c) => c.command));
const registered = new Set(registeredCommands);
const unregisteredDeclared = [...declared].filter((c) => !registered.has(c));
const undeclaredRegistered = [...registered].filter((c) => !declared.has(c));
if (unregisteredDeclared.length || undeclaredRegistered.length) {
    console.error('command manifest mismatch: declared-not-registered=' + unregisteredDeclared.join(',') + ' registered-not-declared=' + undeclaredRegistered.join(','));
    process.exit(1);
}
const activation = new Set(pkg.activationEvents || []);
for (const cmd of declared) {
    if (!activation.has('onCommand:' + cmd)) {
        console.error('activationEvents missing onCommand:' + cmd);
        process.exit(1);
    }
}
for (const ev of activation) {
    if (ev.startsWith('onCommand:') && !declared.has(ev.slice('onCommand:'.length))) {
        console.error('activationEvents references undeclared command: ' + ev);
        process.exit(1);
    }
}
for (const [menu, entries] of Object.entries((pkg.contributes && pkg.contributes.menus) || {})) {
    for (const entry of entries || []) {
        if (!declared.has(entry.command) || !registered.has(entry.command)) {
            console.error('menu ' + menu + ' references unknown command: ' + entry.command);
            process.exit(1);
        }
    }
}
for (const kb of (pkg.contributes && pkg.contributes.keybindings) || []) {
    if (!declared.has(kb.command) || !registered.has(kb.command)) {
        console.error('keybinding references unknown command: ' + kb.command);
        process.exit(1);
    }
}
const refs = [];
(function walk(v) {
    if (typeof v === 'string') {
        const m = /^%([^%]+)%$/.exec(v);
        if (m) refs.push(m[1]);
    } else if (Array.isArray(v)) v.forEach(walk);
    else if (v && typeof v === 'object') Object.values(v).forEach(walk);
})(pkg);
for (const key of refs) {
    if (!(key in nlsEn) || !(key in nlsZh)) {
        console.error('package.json references missing nls key: ' + key);
        process.exit(1);
    }
}
for (const key of Object.keys(nlsEn)) {
    if (!(key in nlsZh)) {
        console.error('package.nls.zh-cn.json is missing key: ' + key);
        process.exit(1);
    }
}
for (const key of Object.keys(nlsZh)) {
    if (!(key in nlsEn)) {
        console.error('package.nls.json is missing key: ' + key);
        process.exit(1);
    }
}
const scopes = (pkg.contributes && pkg.contributes.semanticTokenScopes) || [];
const icgScopes = scopes.find((s) => s.language === 'icg');
if (!icgScopes || !icgScopes.scopes || !icgScopes.scopes.device || !icgScopes.scopes.logicType || !icgScopes.scopes.builtin) {
    console.error('semanticTokenScopes missing device/logicType/builtin mapping');
    process.exit(1);
}

// Grammar/snippet audit regressions.
function grammarMatches(grammar, scopeName, token) {
    let found = false;
    (function walk(v) {
        if (Array.isArray(v)) return v.forEach(walk);
        if (!v || typeof v !== 'object') return;
        if (v.name === scopeName && typeof v.match === 'string') {
            try {
                if (new RegExp(v.match).test(token)) found = true;
            } catch (err) {
                // ignore a pattern this simple checker cannot compile
            }
        }
        Object.values(v).forEach(walk);
    })(grammar);
    return found;
}
const icgGrammar = JSON.parse(fs.readFileSync(path.join(__dirname, 'syntaxes', 'icg.tmLanguage.json'), 'utf8'));
const ic10Grammar = JSON.parse(fs.readFileSync(path.join(__dirname, 'syntaxes', 'ic10.tmLanguage.json'), 'utf8'));
for (const kw of ['label', 'goto', 'call', 'ret']) {
    if (!grammarMatches(icgGrammar, 'keyword.control.icg', kw)) {
        console.error('icg grammar missing keyword ' + kw);
        process.exit(1);
    }
}
if (!grammarMatches(icgGrammar, 'storage.type.icg', 'str')) {
    console.error('icg grammar missing str type');
    process.exit(1);
}
for (const b of ['readByIdSlot', 'writeByIdSlot', 'jumpRel', 'isLoadValid', 'isStoreValid', 'readReagentById', 'writeReagentById']) {
    if (!grammarMatches(icgGrammar, 'support.function.icg', b)) {
        console.error('icg grammar missing builtin ' + b);
        process.exit(1);
    }
}
for (const recv of ['CelestialTracking', 'OccupancyInstruction', 'RocketAvionicsInstruction', 'SiloInstruction', 'SuitStorageInstruction']) {
    if (!grammarMatches(icgGrammar, 'constant.other.enum.icg', recv + '.Foo') || !grammarMatches(ic10Grammar, 'constant.other.enum.ic10', recv + '.Foo')) {
        console.error('grammar missing enum receiver ' + recv);
        process.exit(1);
    }
}
const snippets = JSON.parse(fs.readFileSync(path.join(__dirname, 'snippets', 'icg.json'), 'utf8'));
const findSnippet = (prefix) => Object.values(snippets).find((s) => s.prefix === prefix || (Array.isArray(s.prefix) && s.prefix.includes(prefix)));
if (!findSnippet('use')) {
    console.error('snippets missing use snippet');
    process.exit(1);
}
const readSnip = findSnippet('read');
if (!readSnip || !readSnip.body.join('').includes('.') || readSnip.body.join('').includes('=')) {
    console.error('read snippet should be a device read, got: ' + JSON.stringify(readSnip));
    process.exit(1);
}
for (const [prefix, want] of [['readbyid', 'IC10 l'], ['writebyid', 'IC10 s']]) {
    const snip = findSnippet(prefix);
    if (!snip || !snip.description.includes(want)) {
        console.error(prefix + ' snippet description should mention ' + want + ': ' + JSON.stringify(snip));
        process.exit(1);
    }
}
if (!panel.includes("changed ? ' changed' : ''")) {
    console.error('deviceCard does not flash changed logic values');
    process.exit(1);
}

ext.deactivate();

const expected = [
    'icg.compile',
    'icg.run',
    'icg.decompile',
    'icg.minify',
    'icg.disasm',
    'icg.graph',
    'icg.tick',
    'icg.tickPanel',
    'icg.restartServer',
    'icg.bench.connect',
    'icg.bench.disconnect',
    'icg.bench.connectionMenu',
    'icg.bench.push',
    'icg.bench.pull',
    'icg.bench.refresh',
    'icg.bench.watch',
    'icg.bench.pause',
    'icg.bench.step',
    'icg.bench.runTicks',
    'icg.bench.reset',
    'icg.bench.ports',
    'icg.bench.writes',
    'icg.bench.compare',
    'icg.bench.exportStack',
    'icg.bench.loadSave',
    'icg.bench.runScenario',
    'icg.bench.openPanel',
    'icg.bench.actions',
    'icg.bench.selectChip',
    'icg.bench.setDevice',
    'icg.bench.pulseDevice',
    'icg.bench.runToLine',
    'icg.bench.setValue',
];
const missing = expected.filter((c) => !registeredCommands.includes(c));
if (missing.length) {
    console.error('missing commands: ' + missing.join(', '));
    process.exit(1);
}
console.log('extension activate/deactivate OK');
