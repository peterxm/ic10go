package main

import (
	"encoding/json"
	"fmt"
	"math"
	"os"
	"path/filepath"
	"sort"
	"strconv"
	"strings"

	"ic10go/internal/cli"
	"ic10go/internal/source"
	"ic10go/internal/testbench"
	"ic10go/internal/vm"
	"ic10go/pkg/ic10"
)

// cmdTestbench drives the in-game testbench mod (tools/ingame-testbench).
// See docs/ingame-testbench.md.
func cmdTestbench(args []string) int {
	args, libDirs := splitLibArgs(args)
	args, lim, ok := splitLimitArgs(args)
	if !ok {
		return 2
	}

	addr := testbench.Addr()
	stableIns, asJSON, all, diff, nanSafe, allowRigDrift := false, false, false, false, false, false
	force := false
	pulse := false
	dataAccessStack := false
	chipName := ""
	asName := ""
	programFile := ""
	playerName := ""
	atArg := ""
	nameFilter := ""
	prefabArg := ""
	idsArg := ""
	radius := 0.0
	offset := 0.0
	offsetSet := false
	rawPush := false
	legacyByID := false
	interval := 250
	count := 0
	sub := ""
	var rest []string

	for i := 0; i < len(args); i++ {
		a := args[i]
		switch {
		case a == "--addr" && i+1 < len(args):
			addr = args[i+1]
			i++
		case strings.HasPrefix(a, "--addr="):
			addr = strings.TrimPrefix(a, "--addr=")
		case a == "--chip" && i+1 < len(args):
			chipName = args[i+1]
			i++
		case strings.HasPrefix(a, "--chip="):
			chipName = strings.TrimPrefix(a, "--chip=")
		case a == "--as" && i+1 < len(args):
			asName = args[i+1]
			i++
		case strings.HasPrefix(a, "--as="):
			asName = strings.TrimPrefix(a, "--as=")
		case a == "--program" && i+1 < len(args):
			programFile = args[i+1]
			i++
		case strings.HasPrefix(a, "--program="):
			programFile = strings.TrimPrefix(a, "--program=")
		case a == "--player" && i+1 < len(args):
			playerName = args[i+1]
			i++
		case strings.HasPrefix(a, "--player="):
			playerName = strings.TrimPrefix(a, "--player=")
		case a == "--at" && i+3 < len(args):
			atArg = args[i+1] + "," + args[i+2] + "," + args[i+3]
			i += 3
		case strings.HasPrefix(a, "--at="):
			atArg = strings.TrimPrefix(a, "--at=")
		case a == "--range" && i+1 < len(args):
			radius, _ = strconv.ParseFloat(args[i+1], 64)
			i++
		case strings.HasPrefix(a, "--range="):
			radius, _ = strconv.ParseFloat(strings.TrimPrefix(a, "--range="), 64)
		case a == "--offset" && i+1 < len(args):
			offset, _ = strconv.ParseFloat(args[i+1], 64)
			offsetSet = true
			i++
		case strings.HasPrefix(a, "--offset="):
			offset, _ = strconv.ParseFloat(strings.TrimPrefix(a, "--offset="), 64)
			offsetSet = true
		case a == "--interval" && i+1 < len(args):
			interval, _ = strconv.Atoi(args[i+1])
			i++
		case strings.HasPrefix(a, "--interval="):
			interval, _ = strconv.Atoi(strings.TrimPrefix(a, "--interval="))
		case a == "--count" && i+1 < len(args):
			count, _ = strconv.Atoi(args[i+1])
			i++
		case a == "--json":
			asJSON = true
		case a == "--name" && i+1 < len(args):
			nameFilter = args[i+1]
			i++
		case strings.HasPrefix(a, "--name="):
			nameFilter = strings.TrimPrefix(a, "--name=")
		case a == "--prefab" && i+1 < len(args):
			prefabArg = args[i+1]
			i++
		case strings.HasPrefix(a, "--prefab="):
			prefabArg = strings.TrimPrefix(a, "--prefab=")
		case a == "--ids" && i+1 < len(args):
			idsArg = args[i+1]
			i++
		case strings.HasPrefix(a, "--ids="):
			idsArg = strings.TrimPrefix(a, "--ids=")
		case a == "--raw":
			rawPush = true
		case a == "--legacy-by-id":
			legacyByID = true
		case a == "--all":
			all = true
		case a == "--force":
			force = true
		case a == "--pulse":
			pulse = true
		case a == "--data-access" && i+1 < len(args):
			dataAccessStack = args[i+1] == "stack"
			i++
		case strings.HasPrefix(a, "--data-access="):
			dataAccessStack = strings.TrimPrefix(a, "--data-access=") == "stack"
		case a == "--diff":
			diff = true
		case a == "--allow-rig-drift":
			// Run anyway when the wiring legitimately differs from the
			// scenario's declared ports (see testbench.CheckRig).
			allowRigDrift = true
		case a == "--stable-ins":
			stableIns = true
		case a == "--nan-safe":
			nanSafe = true
		case a == "-h" || a == "--help":
			if h, ok := cli.CommandHelp(lang, "testbench"); ok {
				fmt.Print(h)
				return 0
			}
			return 2
		default:
			if sub == "" {
				sub = a
			} else {
				rest = append(rest, a)
			}
		}
	}

	var chip any
	if chipName != "" {
		chip = chipSelector(chipName)
	}

	switch sub {
	case "ping":
		return benchPing(addr, asJSON)
	case "list":
		return benchList(addr, asJSON)
	case "players":
		return benchPlayers(addr, asJSON)
	case "server":
		return benchServer(addr, asJSON)
	case "serverlist":
		return benchServerList(addr, asJSON)
	case "netdump":
		return benchNetDump(addr)
	case "locate":
		return benchLocate(addr, chipName, programFile, atArg, radius, asJSON)
	case "hud":
		return benchHud(addr, chipName, playerName, rest, offset, offsetSet, asJSON)
	case "push":
		var file string
		if len(rest) > 0 {
			file = rest[0]
		}
		return benchPush(addr, file, chip, asName, stableIns, nanSafe, dataAccessStack, legacyByID, libDirs, lim, asJSON, rawPush)
	case "state":
		return benchState(addr, chip, all, asJSON)
	case "program":
		return benchProgram(addr, chip, asJSON)
	case "set":
		return benchSet(addr, chip, rest, force, pulse, asJSON)
	case "stackids":
		return benchStackIDs(addr, chip, rest, asJSON)
	case "step":
		n, err := parseCountArg(rest, 1, "step count")
		if err != nil {
			fmt.Fprintln(os.Stderr, "ic10c:", err)
			return 2
		}
		return benchStep(addr, chip, n, asJSON)
	case "trace":
		n, err := parseCountArg(rest, 1, "trace count")
		if err != nil {
			fmt.Fprintln(os.Stderr, "ic10c:", err)
			return 2
		}
		return benchTrace(addr, chip, n, asJSON)
	case "ports":
		return benchPorts(addr, chip, asJSON)
	case "devices":
		return benchDevices(addr, chip, nameFilter, asJSON)
	case "device":
		return benchDeviceById(addr, idsArg, asJSON)
	case "find":
		return benchFind(addr, nameFilter, prefabArg, asJSON)
	case "net":
		return benchNet(addr, chip, asJSON)
	case "pause":
		return benchPause(addr, rest, asJSON)
	case "runto":
		line, max, err := parseRunToArgs(rest)
		if err != nil {
			fmt.Fprintln(os.Stderr, "ic10c:", err)
			return 2
		}
		return benchRunTo(addr, chip, line, max, asJSON)
	case "setreg":
		return benchSetReg(addr, chip, rest, asJSON)
	case "run":
		var file string
		if len(rest) > 0 {
			file = rest[0]
		}
		return benchRun(addr, file, chip, stableIns, nanSafe, libDirs, lim, diff, allowRigDrift, asJSON)
	case "watch":
		return benchWatch(addr, chip, interval, count, asJSON)
	case "saves":
		return benchSaves(addr, asJSON)
	case "load":
		return benchLoad(addr, rest, asJSON)
	case "world":
		return benchWorld(addr, asJSON)
	case "help", "":
		if h, ok := cli.CommandHelp(lang, "testbench"); ok {
			fmt.Print(h)
			return 0
		}
		return 2
	default:
		fmt.Fprintln(os.Stderr, cli.UnknownCommand(lang, "testbench "+sub))
		return 2
	}
}

func benchDial(addr string) (*testbench.Client, int) {
	c, err := testbench.Dial(addr)
	if err != nil {
		fmt.Fprintln(os.Stderr, "ic10c:", err)
		return nil, 2
	}
	return c, 0
}

func benchPing(addr string, asJSON bool) int {
	c, rc := benchDial(addr)
	if c == nil {
		return rc
	}
	defer c.Close()
	h, err := c.Ping()
	if err != nil {
		fmt.Fprintln(os.Stderr, "ic10c:", err)
		return 2
	}
	if asJSON {
		return printJSON(h)
	}
	fmt.Printf("mod        %s %s\n", h.Mod, h.Version)
	fmt.Printf("game       %s\n", h.GameVersion)
	fmt.Printf("paused     %v\n", h.Paused)
	fmt.Printf("chips      %d\n", h.Chips)
	return 0
}

// benchServer prints the game's current network session (the server a client
// is connected to, or the local host).
func benchServer(addr string, asJSON bool) int {
	c, rc := benchDial(addr)
	if c == nil {
		return rc
	}
	defer c.Close()
	s, err := c.Server()
	if err != nil {
		fmt.Fprintln(os.Stderr, "ic10c:", err)
		return 1
	}
	if asJSON {
		return printJSON(s)
	}
	role := s.Role
	switch role {
	case "client":
		role = "客户端（连入）"
	case "server":
		role = "主机（本机开服）"
	}
	host := s.Address
	if host == "" && (s.Role == "server" || s.Role == "") {
		host = s.LocalIP // only the host's own address is the local IP
	}
	if host != "" && s.Port != "" {
		host += ":" + s.Port
	}
	if role != "" {
		fmt.Printf("role    %s\n", role)
	}
	if s.State != "" {
		fmt.Printf("state   %s\n", s.State)
	}
	if s.Name != "" {
		fmt.Printf("name    %s\n", s.Name)
	}
	if host != "" {
		fmt.Printf("server  %s\n", host)
	} else if s.Role == "client" {
		peer := ""
		for _, v := range []string{s.HostSteamID, s.HostID, s.Lobby} {
			if v != "" && v != "0" && v != "-1" {
				peer = v
				break
			}
		}
		if peer != "" {
			fmt.Printf("peer    %s\n", peer)
		}
	}
	if s.Map != "" {
		fmt.Printf("map     %s\n", s.Map)
	}
	if s.MaxPlayers > 0 {
		fmt.Printf("players %d/%d\n", s.Players, s.MaxPlayers)
	}
	if s.SteamID != "" {
		fmt.Printf("steamId %s\n", s.SteamID)
	}
	if s.HostID != "" && s.HostID != "-1" {
		fmt.Printf("hostId  %s\n", s.HostID)
	}
	if s.HostSteamID != "" && s.HostSteamID != "0" {
		fmt.Printf("hostSteam %s\n", s.HostSteamID)
	}
	if s.Lobby != "" {
		fmt.Printf("lobby   %s\n", s.Lobby)
	}
	if s.Transport != "" {
		fmt.Printf("transport %s\n", s.Transport)
	}
	for _, cn := range s.Connections {
		fmt.Printf("conn    %s  %s  %dms\n", cn.ID, cn.Name, cn.Ping)
	}
	if s.Error != "" {
		fmt.Printf("error   %s\n", s.Error)
	}
	if s.ConnectionsError != "" {
		fmt.Printf("connErr %s\n", s.ConnectionsError)
	}
	return 0
}

// benchNetDump prints the mod's networking diagnostic dump (raw JSON).
func benchNetDump(addr string) int {
	c, rc := benchDial(addr)
	if c == nil {
		return rc
	}
	defer c.Close()
	raw, err := c.Call("netdump", nil)
	if err != nil {
		fmt.Fprintln(os.Stderr, "ic10c:", err)
		return 1
	}
	var v any
	if json.Unmarshal(raw, &v) != nil {
		fmt.Println(string(raw))
		return 0
	}
	b, _ := json.MarshalIndent(v, "", "  ")
	fmt.Println(string(b))
	return 0
}

// benchServerList prints the game's server-browser list.
func benchServerList(addr string, asJSON bool) int {
	c, rc := benchDial(addr)
	if c == nil {
		return rc
	}
	defer c.Close()
	list, err := c.ServerList()
	if err != nil {
		fmt.Fprintln(os.Stderr, "ic10c:", err)
		return 1
	}
	if asJSON {
		return printJSON(list)
	}
	if len(list) == 0 {
		fmt.Println("no servers (open the in-game server browser once)")
		return 0
	}
	for _, s := range list {
		host := s.Address
		if host != "" && s.Port != "" {
			host += ":" + s.Port
		}
		lock := " "
		if s.Password {
			lock = "🔒"
		}
		fmt.Printf("  %-44s %-22s %2d/%-2d %4dms %s %s\n",
			clip(s.Name, 44), host, s.Players, s.MaxPlayers, s.Latency, lock, s.Version)
	}
	return 0
}

func clip(s string, n int) string {
	if len(s) <= n {
		return s
	}
	return s[:n-1] + "…"
}

func benchList(addr string, asJSON bool) int {
	c, rc := benchDial(addr)
	if c == nil {
		return rc
	}
	defer c.Close()
	chips, err := c.ListChips()
	if err != nil {
		fmt.Fprintln(os.Stderr, "ic10c:", err)
		return 1
	}
	if asJSON {
		return printJSON(map[string]any{"chips": chips})
	}
	if len(chips) == 0 {
		fmt.Println("no chips (load the test-bench save)")
		return 0
	}
	for _, ch := range chips {
		line := fmt.Sprintf("  [%d] %-24s %s", ch.Index, ch.Name, ch.Prefab)
		if ch.Lines > 0 {
			line += fmt.Sprintf("  %d lines", ch.Lines)
		}
		if ch.Powered != nil && !*ch.Powered {
			line += "  " + powerText(ch.Powered, ch.Lines)
		}
		if ch.Fingerprint != "" {
			line += "  fp=" + ch.Fingerprint
		}
		if ch.Pos != nil {
			line += fmt.Sprintf("  @(%s)", ch.Pos.String())
		}
		fmt.Println(line)
	}
	return 0
}

// powerText labels a host that is not powered; an unpowered host reads as an
// empty program, which otherwise looks like "the code can't be downloaded".
func powerText(powered *bool, lines int) string {
	if powered != nil && !*powered {
		if lang == cli.ZH {
			return "未通电（看不到程序）"
		}
		return "no power (program hidden)"
	}
	return ""
}

// benchLocate reports where a chip is. With --program FILE it finds the chip(s)
// running that program (matching the source fingerprint the mod reports);
// otherwise it prints the position of the chip selected by --chip (name, prefab
// or index).
// benchPlayers lists the players in the world, nearest first.
func benchPlayers(addr string, asJSON bool) int {
	c, rc := benchDial(addr)
	if c == nil {
		return rc
	}
	defer c.Close()
	players, err := c.Players()
	if err != nil {
		fmt.Fprintln(os.Stderr, "ic10c:", err)
		return 1
	}
	if asJSON {
		return printJSON(map[string]any{"players": players})
	}
	if len(players) == 0 {
		fmt.Println("no players")
		return 0
	}
	for _, p := range players {
		name := p.Name
		if name == "" {
			name = "(无名)"
		}
		line := fmt.Sprintf("  %-18s", name)
		if p.Self {
			line += " (你)"
		} else if p.Body {
			line += " 尸体袋"
		} else if p.Online != nil {
			if *p.Online {
				line += " 在线"
			} else if p.Trackable != nil && *p.Trackable {
				line += " 离线(角色在)"
			} else {
				line += " 离线"
			}
		}
		if p.Dist != nil {
			line += fmt.Sprintf("  %7.1f m", *p.Dist)
		}
		if p.Pos != nil {
			line += fmt.Sprintf("  @(%s)", p.Pos.String())
		}
		fmt.Println(line)
	}
	return 0
}

func benchLocate(addr, chipName, programFile, atArg string, radius float64, asJSON bool) int {
	c, rc := benchDial(addr)
	if c == nil {
		return rc
	}
	defer c.Close()
	chips, err := c.ListChips()
	if err != nil {
		fmt.Fprintln(os.Stderr, "ic10c:", err)
		return 1
	}

	if atArg != "" {
		p, ok := parseXYZ(atArg)
		if !ok {
			fmt.Fprintf(os.Stderr, "ic10c: bad --at %q (want X Y Z)\n", atArg)
			return 2
		}
		return locateByPos(chips, p, radius, asJSON)
	}

	if programFile != "" {
		data, err := os.ReadFile(programFile)
		if err != nil {
			fmt.Fprintln(os.Stderr, "ic10c:", err)
			return 2
		}
		fp := testbench.Fingerprint(string(data))
		var hits []testbench.Chip
		for _, ch := range chips {
			if ch.Fingerprint != "" && ch.Fingerprint == fp {
				hits = append(hits, ch)
			}
		}
		if asJSON {
			return printJSON(map[string]any{"fp": fp, "program": programFile, "chips": hits})
		}
		if len(hits) == 0 {
			fmt.Printf("no chip runs %s (fp %s)\n", programFile, fp)
			return 1
		}
		fmt.Printf("%d chip(s) run %s (fp %s):\n", len(hits), programFile, fp)
		for _, ch := range hits {
			printChipLocation(ch)
		}
		return 0
	}

	matches := locateMatches(chips, chipName)
	if asJSON {
		return printJSON(map[string]any{"chips": matches})
	}
	if len(matches) == 0 {
		fmt.Fprintln(os.Stderr, "ic10c: no matching chip")
		return 1
	}
	for _, ch := range matches {
		printChipLocation(ch)
	}
	return 0
}

// parseXYZ parses "x,y,z" or "x y z" into three numbers.
func parseXYZ(s string) ([3]float64, bool) {
	fields := strings.FieldsFunc(s, func(r rune) bool { return r == ',' || r == ' ' || r == '\t' })
	if len(fields) != 3 {
		return [3]float64{}, false
	}
	var p [3]float64
	for i, f := range fields {
		v, err := strconv.ParseFloat(f, 64)
		if err != nil {
			return [3]float64{}, false
		}
		p[i] = v
	}
	return p, true
}

// posHit is a chip found by position, with its distance from the query point.
type posHit struct {
	chip testbench.Chip
	dist float64
}

// locateByPos finds hosts at a coordinate: an exact match (coordinates rounded
// to whole numbers, so decimals are ignored) and, when radius > 0, everything
// within that distance.
func locateByPos(chips []testbench.Chip, p [3]float64, radius float64, asJSON bool) int {
	var exact, near []posHit
	for _, ch := range chips {
		if ch.Pos == nil {
			continue
		}
		dx := ch.Pos.X - p[0]
		dy := ch.Pos.Y - p[1]
		dz := ch.Pos.Z - p[2]
		d := math.Sqrt(dx*dx + dy*dy + dz*dz)
		ex := math.Round(ch.Pos.X) == math.Round(p[0]) &&
			math.Round(ch.Pos.Y) == math.Round(p[1]) &&
			math.Round(ch.Pos.Z) == math.Round(p[2])
		if ex {
			exact = append(exact, posHit{ch, d})
		} else if radius > 0 && d <= radius {
			near = append(near, posHit{ch, d})
		}
	}
	byDist := func(s []posHit) {
		for i := 1; i < len(s); i++ {
			for j := i; j > 0 && s[j].dist < s[j-1].dist; j-- {
				s[j], s[j-1] = s[j-1], s[j]
			}
		}
	}
	byDist(exact)
	byDist(near)

	if asJSON {
		type hitJSON struct {
			Chip testbench.Chip `json:"chip"`
			Dist float64        `json:"dist"`
		}
		conv := func(s []posHit) []hitJSON {
			out := make([]hitJSON, 0, len(s))
			for _, h := range s {
				out = append(out, hitJSON{h.chip, h.dist})
			}
			return out
		}
		return printJSON(map[string]any{
			"at":    map[string]float64{"x": p[0], "y": p[1], "z": p[2]},
			"range": radius,
			"exact": conv(exact),
			"near":  conv(near),
		})
	}
	fmt.Printf("精确位置（四舍五入 = %.0f, %.0f, %.0f）: %d 个\n", p[0], p[1], p[2], len(exact))
	for _, h := range exact {
		fmt.Println("  " + chipSummary(h.chip))
	}
	if radius > 0 {
		fmt.Printf("大致位置（≤ %.1f，已排除精确）: %d 个\n", radius, len(near))
		for _, h := range near {
			fmt.Printf("  %6.1f  %s\n", h.dist, chipSummary(h.chip))
		}
	}
	return 0
}

// chipSummary renders a chip on one line.
func chipSummary(ch testbench.Chip) string {
	name := ch.Name
	if name == "" {
		name = ch.Prefab
	}
	s := fmt.Sprintf("[%d] %s  %s", ch.Index, name, ch.Prefab)
	if ch.Lines > 0 {
		s += fmt.Sprintf("  %d lines", ch.Lines)
	}
	if ch.Fingerprint != "" {
		s += "  fp=" + ch.Fingerprint
	}
	if ch.Pos != nil {
		s += fmt.Sprintf("  @(%s)", ch.Pos.String())
	}
	return s
}

// locateMatches selects the chips to report: by index or loose name/prefab match
// when one is given, else the first chip that has a program.
func locateMatches(chips []testbench.Chip, chipName string) []testbench.Chip {
	var matches []testbench.Chip
	if chipName != "" {
		if n, err := strconv.Atoi(chipName); err == nil {
			for _, ch := range chips {
				if ch.Index == n {
					matches = append(matches, ch)
				}
			}
			return matches
		}
		norm := normalizeName(chipName)
		for _, ch := range chips {
			n := normalizeName(ch.Name)
			p := normalizeName(ch.Prefab)
			if n == norm || p == norm || strings.Contains(n, norm) || strings.Contains(p, norm) {
				matches = append(matches, ch)
			}
		}
		return matches
	}
	for _, ch := range chips {
		if ch.Programmable == nil || *ch.Programmable {
			return append(matches, ch)
		}
	}
	if len(chips) > 0 {
		return append(matches, chips[0])
	}
	return matches
}

// benchHud drives the in-game overlay: `hud` prints its state, `hud on|off`
// toggles it, `hud clear` drops the target, `hud X Y Z` tracks a point and
// `hud --chip NAME|INDEX` tracks a chip's host.
func benchHud(addr, chipName, playerName string, args []string, offset float64, offsetSet, asJSON bool) int {
	c, rc := benchDial(addr)
	if c == nil {
		return rc
	}
	defer c.Close()

	// --id / --label name a device by ReferenceId (what the editor's device rows
	// show), so any device can be tracked, not just a chip.
	var devID int
	var devLabel string
	kept := make([]string, 0, len(args))
	for i := 0; i < len(args); i++ {
		switch args[i] {
		case "--id":
			if i+1 < len(args) {
				i++
				devID, _ = strconv.Atoi(args[i])
			}
		case "--label":
			if i+1 < len(args) {
				i++
				devLabel = args[i]
			}
		default:
			kept = append(kept, args[i])
		}
	}
	args = kept

	req := map[string]any{}
	if offsetSet {
		req["offset"] = offset
	}
	if playerName != "" {
		req["target"] = map[string]any{"player": playerName}
	} else if chipName != "" {
		req["target"] = map[string]any{"chip": chipSelector(chipName)}
	} else if devID > 0 {
		t := map[string]any{"id": devID}
		if devLabel != "" {
			t["label"] = devLabel
		}
		req["target"] = t
	}
	if len(args) > 0 && chipName == "" && playerName == "" && devID == 0 {
		switch strings.ToLower(args[0]) {
		case "on", "true", "1":
			req["on"] = true
		case "off", "false", "0":
			req["on"] = false
		case "clear", "none":
			req["clear"] = true
		default:
			if len(args) < 3 {
				fmt.Fprintln(os.Stderr, "ic10c: usage: ic10c testbench hud [on|off|clear|X Y Z] [--chip NAME|INDEX] [--id REFID] [--label NAME]")
				return 2
			}
			x, e1 := strconv.ParseFloat(args[0], 64)
			y, e2 := strconv.ParseFloat(args[1], 64)
			z, e3 := strconv.ParseFloat(args[2], 64)
			if e1 != nil || e2 != nil || e3 != nil {
				fmt.Fprintf(os.Stderr, "ic10c: bad coordinates %q %q %q\n", args[0], args[1], args[2])
				return 2
			}
			req["target"] = map[string]any{"x": x, "y": y, "z": z}
		}
	}

	st, err := c.Hud(req)
	if err != nil {
		fmt.Fprintln(os.Stderr, "ic10c:", err)
		return 1
	}
	if asJSON {
		return printJSON(st)
	}
	fmt.Printf("HUD   %s   朝向偏移 %.0f°\n", onOff(st.On), st.Offset)
	if st.Player != nil {
		fmt.Printf("玩家  X %7.1f  Y %7.1f  Z %7.1f    朝向 %.0f°  俯仰 %.0f°\n",
			st.Player.X, st.Player.Y, st.Player.Z, st.Player.Yaw, st.Player.Pitch)
	}
	if st.Target != nil {
		label := ""
		if st.Target.Label != "" {
			label = "  " + st.Target.Label
		}
		fmt.Printf("目标  X %7.1f  Y %7.1f  Z %7.1f%s\n", st.Target.X, st.Target.Y, st.Target.Z, label)
		if st.Player != nil {
			dx, dy, dz := st.Target.X-st.Player.X, st.Target.Y-st.Player.Y, st.Target.Z-st.Player.Z
			dist := math.Sqrt(dx*dx + dy*dy + dz*dz)
			fmt.Printf("      距离 %.1f m\n", dist)
		}
	} else {
		fmt.Println("目标  未设置（hud X Y Z / hud --chip NAME）")
	}
	return 0
}

// chipSelector maps a CLI chip argument to a protocol selector: a plain number
// is an index, anything else a name.
func chipSelector(s string) any {
	if n, err := strconv.Atoi(s); err == nil {
		return map[string]any{"index": n}
	}
	return map[string]any{"name": s}
}

func onOff(b bool) string {
	if b {
		return "on"
	}
	return "off"
}

func printChipLocation(ch testbench.Chip) {
	name := ch.Name
	if name == "" {
		name = ch.Prefab
	}
	fmt.Printf("[%d] %s  %s", ch.Index, name, ch.Prefab)
	if ch.Lines > 0 {
		fmt.Printf("  %d lines", ch.Lines)
	}
	if ch.Fingerprint != "" {
		fmt.Printf("  fp=%s", ch.Fingerprint)
	}
	fmt.Println()
	if ch.Powered != nil && !*ch.Powered {
		fmt.Printf("     %s\n", powerText(ch.Powered, ch.Lines))
	}
	if ch.Pos != nil {
		fmt.Printf("     at (%s)\n", ch.Pos.String())
	}
}

// parseCountArg parses an optional non-negative integer count argument (used by
// step/trace); a non-numeric value is an error, never silently 0.
func parseCountArg(rest []string, def int, what string) (int, error) {
	if len(rest) == 0 {
		return def, nil
	}
	n, err := strconv.Atoi(rest[0])
	if err != nil {
		return 0, fmt.Errorf("bad %s %q (want an integer)", what, rest[0])
	}
	if n < 0 {
		return 0, fmt.Errorf("%s must be >= 0 (got %d)", what, n)
	}
	return n, nil
}

// parseRunToArgs parses `runto`'s `--line N` (or positional N) and optional
// `--max N`. Numeric parse errors fail loudly rather than becoming 0.
func parseRunToArgs(rest []string) (line, max int, err error) {
	line, max = -1, 20000
	for i := 0; i < len(rest); i++ {
		switch rest[i] {
		case "--line":
			if i+1 >= len(rest) {
				return line, max, fmt.Errorf("--line needs an integer")
			}
			i++
			n, e := strconv.Atoi(rest[i])
			if e != nil {
				return line, max, fmt.Errorf("bad --line %q (want an integer)", rest[i])
			}
			line = n
		case "--max":
			if i+1 >= len(rest) {
				return line, max, fmt.Errorf("--max needs an integer")
			}
			i++
			n, e := strconv.Atoi(rest[i])
			if e != nil {
				return line, max, fmt.Errorf("bad --max %q (want an integer)", rest[i])
			}
			if n < 1 {
				return line, max, fmt.Errorf("--max must be >= 1 (got %d)", n)
			}
			max = n
		default:
			if strings.HasPrefix(rest[i], "-") {
				return line, max, fmt.Errorf("unknown runto flag %q", rest[i])
			}
			n, e := strconv.Atoi(rest[i])
			if e != nil {
				return line, max, fmt.Errorf("bad line %q (want an integer)", rest[i])
			}
			line = n
		}
	}
	if line < 0 {
		return line, max, fmt.Errorf("usage: ic10c testbench runto --line N [--max N]")
	}
	return line, max, nil
}

// benchRunTo steps instruction by instruction until the chip reaches a line
// (`--line N`), so "run to cursor" is a single round trip. `--max N` caps how
// many instructions run (default 20000). It auto-pauses and restores the
// previous pause state.
func benchRunTo(addr string, chip any, line, max int, asJSON bool) int {
	c, rc := benchDial(addr)
	if c == nil {
		return rc
	}
	defer c.Close()
	resume, perr := benchPauseForRun(c)
	if perr != nil {
		fmt.Fprintln(os.Stderr, "ic10c:", perr)
		return 2
	}
	defer resume()
	res, err := c.RunTo(line, max, chip)
	if err != nil {
		fmt.Fprintln(os.Stderr, "ic10c:", err)
		return 1
	}
	if asJSON {
		printJSON(res)
		if res.Error != nil {
			return 2
		}
		return 0
	}
	if res.Error != nil {
		fmt.Fprintln(os.Stderr, "ic10c: the chip is stuck on an error:", res.Error)
		return 2
	}
	if res.Reached != nil && !*res.Reached {
		fmt.Fprintf(os.Stderr, "ic10c: warning: the chip did not reach line %d (stopped at %v after %d instructions; it may be in an error state or loop past the line)\n",
			line, res.Line, res.Steps)
	}
	fmt.Printf("ran %d instructions, line=%v\n", res.Steps, res.Line)
	return 0
}

// pokeSpec is one `setreg` request: a register name or a stack slot, plus value.
type pokeSpec struct {
	reg   string
	stack int
	value float64
}

// benchSetReg pokes chip state while the world is paused: `--reg r3=5`,
// `--reg sp=12`, `--stack 4=9`. It is what the watch panel's "change value" uses.
// A client is not authoritative over the host's chip, so only local runs count.
func benchSetReg(addr string, chip any, rest []string, asJSON bool) int {
	var pokes []pokeSpec
	for i := 0; i < len(rest); i++ {
		kind := rest[i]
		if kind != "--reg" && kind != "--stack" {
			continue
		}
		if i+1 >= len(rest) {
			fmt.Fprintf(os.Stderr, "ic10c: %s needs NAME=VALUE\n", kind)
			return 2
		}
		i++
		eq := strings.IndexByte(rest[i], '=')
		if eq <= 0 || eq == len(rest[i])-1 {
			fmt.Fprintf(os.Stderr, "ic10c: bad %s %q (want NAME=VALUE)\n", kind, rest[i])
			return 2
		}
		name := rest[i][:eq]
		v, err := strconv.ParseFloat(rest[i][eq+1:], 64)
		if err != nil {
			fmt.Fprintf(os.Stderr, "ic10c: bad value in %q\n", rest[i])
			return 2
		}
		p := pokeSpec{reg: name, stack: -1, value: v}
		if kind == "--stack" {
			n, err := strconv.Atoi(name)
			if err != nil || n < 0 {
				fmt.Fprintf(os.Stderr, "ic10c: bad stack slot %q\n", name)
				return 2
			}
			p.stack = n
		}
		pokes = append(pokes, p)
	}
	if len(pokes) == 0 {
		fmt.Fprintln(os.Stderr, "ic10c: usage: ic10c testbench setreg --reg r3=5 | --stack 4=9")
		return 2
	}
	c, rc := benchDial(addr)
	if c == nil {
		return rc
	}
	defer c.Close()
	applied := 0
	for _, p := range pokes {
		res, err := c.SetReg(p.reg, p.stack, p.value, chip)
		if err != nil {
			fmt.Fprintln(os.Stderr, "ic10c:", err)
			return 1
		}
		applied++
		if !asJSON {
			if res.Stack != nil {
				fmt.Printf("stack[%d] = %v\n", *res.Stack, res.Value)
			} else {
				fmt.Printf("%s = %v\n", res.Reg, res.Value)
			}
		}
	}
	if asJSON {
		return printJSON(map[string]any{"applied": applied})
	}
	return 0
}

func benchStep(addr string, chip any, ticks int, asJSON bool) int {
	c, rc := benchDial(addr)
	if c == nil {
		return rc
	}
	defer c.Close()
	resume, perr := benchPauseForRun(c)
	if perr != nil {
		fmt.Fprintln(os.Stderr, "ic10c:", perr)
		return 2
	}
	defer resume()
	res, err := c.Step(ticks, chip)
	if err != nil {
		fmt.Fprintln(os.Stderr, "ic10c:", err)
		return 1
	}
	if asJSON {
		printJSON(res)
		if res.Error != nil {
			return 2
		}
		return 0
	}
	fmt.Printf("stepped %d ticks, line=%v\n", res.Ticks, res.Line)
	if res.Error != nil {
		// Nothing advanced: the chip is pinned on an error line and every tick
		// re-runs it (review B22).
		fmt.Fprintln(os.Stderr, "ic10c: the chip is stuck on an error, so the step did nothing:", res.Error)
		return 2
	}
	return 0
}

func benchTrace(addr string, chip any, n int, asJSON bool) int {
	c, rc := benchDial(addr)
	if c == nil {
		return rc
	}
	defer c.Close()
	resume, perr := benchPauseForRun(c)
	if perr != nil {
		fmt.Fprintln(os.Stderr, "ic10c:", perr)
		return 2
	}
	defer resume()
	res, err := c.Trace(n, chip)
	if err != nil {
		fmt.Fprintln(os.Stderr, "ic10c:", err)
		return 1
	}
	if asJSON {
		printJSON(res)
		if res.Error != nil {
			return 2
		}
		return 0
	}
	fmt.Printf("traced %d instruction(s), %d storage hit(s)\n", res.Steps, res.HitCount)
	for _, h := range res.Hits {
		fmt.Printf("  L%d  %s\n", h.PC, h.Text)
	}
	if res.Error != nil {
		fmt.Fprintln(os.Stderr, "ic10c: the chip is stuck on an error, so trace stopped:", res.Error)
		return 2
	}
	return 0
}

func benchSaves(addr string, asJSON bool) int {
	c, rc := benchDial(addr)
	if c == nil {
		return rc
	}
	defer c.Close()
	raw, err := c.Call("world.saves", nil)
	if err != nil {
		fmt.Fprintln(os.Stderr, "ic10c:", err)
		return 1
	}
	var res struct {
		Saves []string `json:"saves"`
	}
	if json.Unmarshal(raw, &res) != nil {
		fmt.Println(string(raw))
		return 0
	}
	if asJSON {
		return printJSON(res)
	}
	for _, s := range res.Saves {
		fmt.Println(" ", s)
	}
	return 0
}

func benchLoad(addr string, args []string, asJSON bool) int {
	if len(args) == 0 {
		fmt.Fprintln(os.Stderr, "ic10c: usage: ic10c testbench load <save-name>")
		return 2
	}
	c, rc := benchDial(addr)
	if c == nil {
		return rc
	}
	defer c.Close()
	raw, err := c.Call("world.load", map[string]any{"save": args[0]})
	if err != nil {
		fmt.Fprintln(os.Stderr, "ic10c:", err)
		return 1
	}
	var res struct {
		Result string `json:"result"`
	}
	json.Unmarshal(raw, &res)
	if asJSON {
		return printJSON(res)
	}
	fmt.Printf("load %q: %s\n", args[0], res.Result)
	return 0
}

func benchWorld(addr string, asJSON bool) int {
	c, rc := benchDial(addr)
	if c == nil {
		return rc
	}
	defer c.Close()
	raw, err := c.Call("world.state", nil)
	if err != nil {
		fmt.Fprintln(os.Stderr, "ic10c:", err)
		return 1
	}
	var res struct {
		State  string `json:"state"`
		World  string `json:"world"`
		Paused bool   `json:"paused"`
	}
	json.Unmarshal(raw, &res)
	if asJSON {
		return printJSON(res)
	}
	fmt.Printf("state  %s\nworld  %s\npaused %v\n", res.State, res.World, res.Paused)
	return 0
}

func benchPorts(addr string, chip any, asJSON bool) int {
	c, rc := benchDial(addr)
	if c == nil {
		return rc
	}
	defer c.Close()
	args := map[string]any{}
	if chip != nil {
		args["chip"] = chip
	}
	raw, err := c.Call("ports", args)
	if err != nil {
		fmt.Fprintln(os.Stderr, "ic10c:", err)
		return 1
	}
	if asJSON {
		fmt.Println(string(raw))
		return 0
	}
	var v any
	if json.Unmarshal(raw, &v) != nil {
		fmt.Println(string(raw))
		return 0
	}
	b, _ := json.MarshalIndent(v, "", "  ")
	fmt.Println(string(b))
	return 0
}

// benchDevices lists the chip's bound + network devices with id/prefab/name and a
// few logic values, so same-named devices (e.g. two "mem1") can be told apart.
func benchDevices(addr string, chip any, nameFilter string, asJSON bool) int {
	c, rc := benchDial(addr)
	if c == nil {
		return rc
	}
	defer c.Close()
	args := map[string]any{}
	if chip != nil {
		args["chip"] = chip
	}
	raw, err := c.Call("ports", args)
	if err != nil {
		fmt.Fprintln(os.Stderr, "ic10c:", err)
		return 1
	}
	if asJSON {
		fmt.Println(string(raw))
		return 0
	}
	var rep struct {
		Devices       []map[string]any `json:"devices"`
		InputNetwork1 []map[string]any `json:"inputNetwork1"`
	}
	if json.Unmarshal(raw, &rep) != nil {
		fmt.Println(string(raw))
		return 0
	}
	seen := map[string]bool{}
	var rows []map[string]any
	add := func(d map[string]any) {
		if d == nil {
			return
		}
		if f := nameFilter; f != "" && !strings.Contains(fmt.Sprint(d["name"]), f) {
			return
		}
		id := fmt.Sprint(d["id"])
		if seen[id] {
			return
		}
		seen[id] = true
		rows = append(rows, d)
	}
	for _, d := range rep.Devices {
		add(d)
	}
	for _, d := range rep.InputNetwork1 {
		add(d)
	}
	if len(rows) == 0 {
		fmt.Println("(no devices; try --json to see the raw ports report)")
		return 0
	}
	lg := func(d map[string]any, key string) any {
		if m, ok := d["logic"].(map[string]any); ok {
			return m[key]
		}
		return nil
	}
	fmt.Printf("%-10s %-12s %-16s %-24s %8s %4s\n", "id", "prefab", "name", "type", "Setting", "On")
	for _, d := range rows {
		fmt.Printf("%-10s %-12s %-16v %-24v %8s %4s\n", numStr(d["id"]), numStr(d["hash"]), d["name"], d["type"], numStr(lg(d, "Setting")), numStr(lg(d, "On")))
	}
	return 0
}

// numStr renders a JSON number as an integer when it is whole (so hashes/ids
// don't print as 1.234e+09).
func numStr(v any) string {
	switch n := v.(type) {
	case float64:
		if n == math.Trunc(n) && !math.IsInf(n, 0) {
			return strconv.FormatInt(int64(n), 10)
		}
		return strconv.FormatFloat(n, 'g', -1, 64)
	case nil:
		return ""
	default:
		return fmt.Sprint(v)
	}
}

// benchFind enumerates world devices (like IC10 lb/lbn) filtered by --name /
// --prefab, so devices not wired to a port can be inspected.
func benchFind(addr, nameFilter, prefabArg string, asJSON bool) int {
	c, rc := benchDial(addr)
	if c == nil {
		return rc
	}
	defer c.Close()
	a := map[string]any{}
	if nameFilter != "" {
		a["name"] = nameFilter
	}
	if prefabArg != "" {
		a["prefab"] = prefabArg
	}
	raw, err := c.Call("find", a)
	if err != nil {
		fmt.Fprintln(os.Stderr, "ic10c:", err)
		return 1
	}
	if asJSON {
		fmt.Println(string(raw))
		return 0
	}
	var rep struct {
		Devices []map[string]any `json:"devices"`
	}
	if json.Unmarshal(raw, &rep) != nil {
		fmt.Println(string(raw))
		return 0
	}
	lg := func(d map[string]any, k string) any {
		if m, ok := d["logic"].(map[string]any); ok {
			return m[k]
		}
		return nil
	}
	fmt.Printf("%-9s %-13s %-18s %-30s %8s %4s\n", "id", "prefabHash", "name", "prefab", "Setting", "On")
	for _, d := range rep.Devices {
		fmt.Printf("%-9s %-13s %-18v %-30v %8s %4s\n", numStr(d["id"]), numStr(lg(d, "PrefabHash")), d["name"], d["prefab"], numStr(lg(d, "Setting")), numStr(lg(d, "On")))
	}
	return 0
}

// benchStackIDs resolves the host-stack slots a program keeps its device
// ReferenceIds in, so they can be handed to `minify --stack-id` without hunting
// for them by hand. Each slot is given as N=SPEC, where SPEC is a ReferenceId or
// a device name (resolved through `find`). With --from-stack the values are read
// straight out of the selected chip's stack instead, which only works when the
// tool is connected to the host: a client is not sent the stack contents.
func benchStackIDs(addr string, chip any, rest []string, asJSON bool) int {
	c, rc := benchDial(addr)
	if c == nil {
		return rc
	}
	defer c.Close()

	slotOf := map[int]string{}
	var order []int
	fromStack := false
	for i := 0; i < len(rest); i++ {
		switch rest[i] {
		case "--from-stack":
			fromStack = true
		case "--slot":
			if i+1 >= len(rest) {
				fmt.Fprintln(os.Stderr, "ic10c: --slot needs N=REFID or N=NAME")
				return 2
			}
			i++
			n, spec, ok := splitSlotSpec(rest[i])
			if !ok {
				fmt.Fprintf(os.Stderr, "ic10c: bad --slot %q (want N=REFID or N=NAME)\n", rest[i])
				return 2
			}
			if _, dup := slotOf[n]; !dup {
				order = append(order, n)
			}
			slotOf[n] = spec
		}
	}
	if len(slotOf) == 0 && !fromStack {
		fmt.Fprintln(os.Stderr, "ic10c: usage: ic10c testbench stackids --slot N=REFID|NAME [--slot …] [--from-stack]")
		return 2
	}

	ids := map[int]int{}

	if fromStack {
		st, err := c.State([]string{"stack"}, true, chip)
		if err != nil {
			fmt.Fprintln(os.Stderr, "ic10c:", err)
			return 1
		}
		if st.Stack == nil {
			fmt.Fprintln(os.Stderr, "ic10c: the mod returned no stack state (is the chip selected and the mod current?)")
			return 1
		}
		slots := order
		if len(slots) == 0 {
			for k, v := range st.Stack.Values {
				if n, err := strconv.Atoi(k); err == nil && v != nil && *v != 0 {
					slots = append(slots, n)
				}
			}
			sort.Ints(slots)
		}
		for _, n := range slots {
			if v := st.Stack.Values[strconv.Itoa(n)]; v != nil {
				ids[n] = int(*v)
			}
		}
	} else {
		for _, n := range order {
			spec := slotOf[n]
			if id, err := strconv.Atoi(spec); err == nil {
				ids[n] = id
				continue
			}
			id, name, err := findByName(c, spec)
			if err != nil {
				fmt.Fprintf(os.Stderr, "ic10c: slot %d: %v\n", n, err)
				return 1
			}
			fmt.Fprintf(os.Stderr, "ic10c: slot %d: %q -> %d\n", n, name, id)
			ids[n] = id
		}
	}

	if asJSON {
		return printJSON(ids)
	}
	parts := make([]string, 0, len(ids))
	for _, n := range sortedKeys(ids) {
		parts = append(parts, fmt.Sprintf("--stack-id %d=%d", n, ids[n]))
	}
	fmt.Println(strings.Join(parts, " "))
	if fromStack && allZero(ids) {
		fmt.Fprintln(os.Stderr, "ic10c: warning: the stack reads all zeros — a client is not sent the stack; "+
			"connect the tool to the host, or resolve the slots by device name instead.")
	}
	return 0
}

// findByName resolves a device name to its ReferenceId via the mod's `find`.
func findByName(c *testbench.Client, name string) (int, string, error) {
	raw, err := c.Call("find", map[string]any{"name": name})
	if err != nil {
		return 0, "", err
	}
	var rep struct {
		Devices []map[string]any `json:"devices"`
	}
	if err := json.Unmarshal(raw, &rep); err != nil {
		return 0, "", err
	}
	if len(rep.Devices) == 0 {
		return 0, "", fmt.Errorf("no device named %q", name)
	}
	d := rep.Devices[0]
	id, _ := d["id"].(float64)
	got, _ := d["name"].(string)
	return int(id), got, nil
}

// splitSlotSpec parses "N=SPEC".
func splitSlotSpec(s string) (int, string, bool) {
	eq := strings.IndexByte(s, '=')
	if eq <= 0 || eq == len(s)-1 {
		return 0, "", false
	}
	n, err := strconv.Atoi(s[:eq])
	if err != nil || n < 0 {
		return 0, "", false
	}
	return n, s[eq+1:], true
}

// allZero reports whether every value is 0 (an unread stack).
func allZero(m map[int]int) bool {
	for _, v := range m {
		if v != 0 {
			return false
		}
	}
	return len(m) > 0
}

// sortedKeys returns the map keys in ascending order.
func sortedKeys(m map[int]int) []int {
	ks := make([]int, 0, len(m))
	for k := range m {
		ks = append(ks, k)
	}
	sort.Ints(ks)
	return ks
}

// benchNet lists the devices on the selected chip's data cable network (the
// lb/lbn view), even when nothing is wired to a port.
func benchNet(addr string, chip any, asJSON bool) int {
	c, rc := benchDial(addr)
	if c == nil {
		return rc
	}
	defer c.Close()
	args := map[string]any{}
	if chip != nil {
		args["chip"] = chip
	}
	raw, err := c.Call("net", args)
	if err != nil {
		fmt.Fprintln(os.Stderr, "ic10c:", err)
		return 1
	}
	if asJSON {
		fmt.Println(string(raw))
		return 0
	}
	var rep struct {
		Devices []map[string]any `json:"devices"`
	}
	if json.Unmarshal(raw, &rep) != nil {
		fmt.Println(string(raw))
		return 0
	}
	lg := func(d map[string]any, k string) any {
		if m, ok := d["logic"].(map[string]any); ok {
			return m[k]
		}
		return nil
	}
	fmt.Printf("%-9s %-13s %-18s %-30s %8s %4s\n", "id", "prefabHash", "name", "prefab", "Setting", "On")
	for _, d := range rep.Devices {
		fmt.Printf("%-9s %-13s %-18v %-30v %8s %4s\n", numStr(d["id"]), numStr(lg(d, "PrefabHash")), d["name"], d["prefab"], numStr(lg(d, "Setting")), numStr(lg(d, "On")))
	}
	return 0
}

// benchDeviceById reads one or more devices by ReferenceId (like readById /
// writeById in a script), regardless of whether they are wired to a port.
func benchDeviceById(addr, idsArg string, asJSON bool) int {
	if idsArg == "" {
		fmt.Fprintln(os.Stderr, "usage: ic10c testbench device --ids 123,456")
		return 2
	}
	var ids []int
	for _, s := range strings.Split(idsArg, ",") {
		if n, err := strconv.Atoi(strings.TrimSpace(s)); err == nil {
			ids = append(ids, n)
		}
	}
	if len(ids) == 0 {
		fmt.Fprintln(os.Stderr, "ic10c: --ids wants a comma-separated list of ReferenceIds")
		return 2
	}
	c, rc := benchDial(addr)
	if c == nil {
		return rc
	}
	defer c.Close()
	raw, err := c.Call("device", map[string]any{"ids": ids})
	if err != nil {
		fmt.Fprintln(os.Stderr, "ic10c:", err)
		return 1
	}
	if asJSON {
		fmt.Println(string(raw))
		return 0
	}
	var v any
	if json.Unmarshal(raw, &v) != nil {
		fmt.Println(string(raw))
		return 0
	}
	b, _ := json.MarshalIndent(v, "", "  ")
	fmt.Println(string(b))
	return 0
}

func benchPush(addr, file string, chip any, asName string, stableIns, nanSafe, dataAccessStack, legacyByID bool, libDirs []string, lim limitArgs, asJSON, raw bool) int {
	if file == "" {
		fmt.Fprintln(os.Stderr, cli.UsageLine(lang, "testbench"))
		return 2
	}
	var code string
	var loaders []string
	blockName := ""
	if raw {
		// Push IC10 verbatim (e.g. a community script): no .icg compilation.
		data, err := os.ReadFile(file)
		if err != nil {
			fmt.Fprintln(os.Stderr, "ic10c:", err)
			return 2
		}
		code = strings.TrimRight(string(data), "\r\n")
	} else {
		opts := ic10.Options{
			StableInsOrder:  stableIns,
			NaNSafe:         nanSafe,
			DataAccessStack: dataAccessStack,
			LegacyByID:      legacyByID,
			MaxLines:        lim.lines,
			MaxBytes:        lim.bytes,
			MaxLineLen:      lim.line,
			Imports:         true,
			LibDirs:         libDirs,
		}
		compiled, rc := benchCompileResult(file, opts)
		if rc != 0 {
			return rc
		}
		block, err := pickChipBlock(compiled.Chips, asName, chipNameOf(chip))
		if err != nil {
			fmt.Fprintln(os.Stderr, "ic10c:", err)
			return 2
		}
		code, loaders = block.Code, block.Loaders
		blockName = block.Name
	}
	// The IC10 editor (and the chip) count a trailing newline as an empty last
	// line, so trim it before uploading.
	code = strings.TrimRight(code, "\r\n")
	for i := range loaders {
		loaders[i] = strings.TrimRight(loaders[i], "\r\n")
	}

	c, rc := benchDial(addr)
	if c == nil {
		return rc
	}
	defer c.Close()
	res, err := c.Push(code, loaders, chip)
	if err != nil {
		fmt.Fprintln(os.Stderr, "ic10c:", err)
		return 1
	}
	if res.CompileError != nil {
		// ok:true with a compileError means the chip kept its previous program;
		// succeeding here would look like a successful upload of a program that
		// never compiled (review B17). Report it, with the JSON if asked.
		if asJSON {
			printJSON(res)
		}
		fmt.Fprintln(os.Stderr, "ic10c: push did not compile; the chip still runs its previous program:", res.CompileError)
		return 2
	}
	if asJSON {
		return printJSON(res)
	}
	label := ""
	if blockName != "" {
		label = " (block " + blockName + ")"
	}
	fmt.Printf("uploaded %d lines to %s%s", res.Lines, chipName(res.Chip), label)
	if len(loaders) > 0 {
		fmt.Printf(" (+%d loader chunks)", len(loaders))
	}
	fmt.Println()
	return 0
}

// pickChipBlock chooses which `chip` block to upload. `asName` is the explicit
// block name (--as); `target` is the in-game chip name (--chip), matched
// loosely so `chip A` maps to a housing named "A CHIP".
func pickChipBlock(chips []ic10.ChipResult, asName, target string) (ic10.ChipResult, error) {
	if len(chips) == 0 {
		return ic10.ChipResult{}, fmt.Errorf("no compiled chip")
	}
	if asName != "" {
		for _, c := range chips {
			if strings.EqualFold(c.Name, asName) {
				return c, nil
			}
		}
		return ic10.ChipResult{}, fmt.Errorf("no chip block named %q (have %s)", asName, chipBlockNames(chips))
	}
	if len(chips) == 1 {
		return chips[0], nil
	}
	if target != "" {
		norm := normalizeName(target)
		for _, c := range chips {
			n := normalizeName(c.Name)
			if n == norm || strings.HasPrefix(norm, n) || strings.HasPrefix(n, norm) {
				return c, nil
			}
		}
	}
	return ic10.ChipResult{}, fmt.Errorf("source has several chip blocks (%s); pass --as NAME or --chip NAME", chipBlockNames(chips))
}

func chipBlockNames(chips []ic10.ChipResult) string {
	var b strings.Builder
	for i, c := range chips {
		if i > 0 {
			b.WriteString(", ")
		}
		b.WriteString(c.Name)
	}
	return b.String()
}

func normalizeName(s string) string {
	var b strings.Builder
	for _, r := range strings.ToUpper(s) {
		if r >= 'A' && r <= 'Z' || r >= '0' && r <= '9' {
			b.WriteRune(r)
		}
	}
	return b.String()
}

func chipNameOf(chip any) string {
	if m, ok := chip.(map[string]any); ok {
		if n, ok := m["name"].(string); ok {
			return n
		}
	}
	return ""
}

func benchProgram(addr string, chip any, asJSON bool) int {
	c, rc := benchDial(addr)
	if c == nil {
		return rc
	}
	defer c.Close()
	args := map[string]any{}
	if chip != nil {
		args["chip"] = chip
	}
	raw, err := c.Call("program", args)
	if err != nil {
		fmt.Fprintln(os.Stderr, "ic10c:", err)
		return 1
	}
	if asJSON {
		fmt.Println(string(raw))
		return 0
	}
	var res struct {
		Lines int    `json:"lines"`
		Code  string `json:"code"`
	}
	if json.Unmarshal(raw, &res) != nil {
		fmt.Println(string(raw))
		return 0
	}
	// Print the source verbatim so it can be redirected to a file; add a final
	// newline only when the chip's source has none (shells dislike that).
	fmt.Print(res.Code)
	if res.Code != "" && !strings.HasSuffix(res.Code, "\n") {
		fmt.Println()
	}
	return 0
}

func benchState(addr string, chip any, all, asJSON bool) int {
	c, rc := benchDial(addr)
	if c == nil {
		return rc
	}
	defer c.Close()
	st, err := c.State(nil, all, chip)
	if err != nil {
		fmt.Fprintln(os.Stderr, "ic10c:", err)
		return 1
	}
	if asJSON {
		return printJSON(st)
	}
	fmt.Printf("chip   %s\n", chipName(st.Chip))
	if st.Line != 0 || st.PC != 0 {
		fmt.Printf("line   %v  (pc %d)\n", st.Line, st.PC)
	}
	if len(st.Registers) > 0 {
		fmt.Println("regs  ", formatRegisters(st.Registers))
	}
	if st.Stack != nil {
		fmt.Printf("stack  sp=%d size=%d\n", st.Stack.SP, st.Stack.Size)
		if all {
			keys := make([]int, 0, len(st.Stack.Values))
			for k := range st.Stack.Values {
				if i, err := strconv.Atoi(k); err == nil {
					keys = append(keys, i)
				}
			}
			sort.Ints(keys)
			for _, i := range keys {
				if v := st.Stack.Values[strconv.Itoa(i)]; v != nil && *v != 0 {
					fmt.Printf("       [%d] = %v\n", i, v)
				}
			}
		} else {
			for i := 0; i <= st.Stack.SP; i++ {
				if v, ok := st.Stack.Values[strconv.Itoa(i)]; ok && v != nil && *v != 0 {
					fmt.Printf("       [%d] = %v\n", i, v)
				}
			}
		}
	}
	for _, d := range st.Devices {
		keys := make([]string, 0, len(d.Logic))
		for k := range d.Logic {
			keys = append(keys, k)
		}
		sortStrings(keys)
		if len(keys) == 0 {
			continue
		}
		fmt.Printf("%s  %s\n", d.Port, d.Prefab)
		for _, k := range keys {
			fmt.Printf("       %s = %v\n", k, d.Logic[k])
		}
		for _, cn := range d.Channels {
			fmt.Printf("       channel[%d] net=%d:", cn.Port, cn.Net)
			for i, v := range cn.Channels {
				if v == nil {
					continue // never written
				}
				fmt.Printf(" Channel%d=%v", i, *v)
			}
			fmt.Println()
		}
	}
	if st.Errors != nil && (st.Errors.Code != "" || st.Errors.Compilation) {
		fmt.Printf("error  %s line=%d\n", st.Errors.Code, st.Errors.Line)
	}
	return 0
}

func benchSet(addr string, chip any, args []string, force, pulse, asJSON bool) int {
	if len(args) == 0 {
		fmt.Fprintln(os.Stderr, "ic10c: usage: ic10c testbench set [--force] [--pulse] d1.Setting=10 id:7030.Setting=2 ...")
		return 2
	}
	writes := make([]testbench.DeviceWrite, 0, len(args))
	for _, a := range args {
		w, ok := parseWrite(a)
		if !ok {
			fmt.Fprintf(os.Stderr, "ic10c: bad write %q (want dN.Logic=value)\n", a)
			return 2
		}
		writes = append(writes, w)
	}
	c, rc := benchDial(addr)
	if c == nil {
		return rc
	}
	defer c.Close()
	req := map[string]any{"writes": writes}
	if force {
		req["force"] = true
	}
	if pulse {
		req["pulse"] = true
	}
	if chip != nil {
		req["chip"] = chip
	}
	var res struct {
		Applied int `json:"applied"`
	}
	if err := c.CallInto("set", req, &res); err != nil {
		fmt.Fprintln(os.Stderr, "ic10c:", err)
		return 1
	}
	if asJSON {
		return printJSON(res)
	}
	fmt.Printf("set %d values\n", res.Applied)
	return 0
}

func benchPause(addr string, args []string, asJSON bool) int {
	on := true
	if len(args) > 0 {
		switch args[0] {
		case "off", "false", "0", "no":
			on = false
		}
	}
	c, rc := benchDial(addr)
	if c == nil {
		return rc
	}
	defer c.Close()
	var res struct {
		Paused    bool `json:"paused"`
		Requested bool `json:"requested"`
	}
	if err := c.CallInto("pause", map[string]any{"on": on}, &res); err != nil {
		fmt.Fprintln(os.Stderr, "ic10c:", err)
		return 1
	}
	if asJSON {
		return printJSON(res)
	}
	fmt.Printf("paused = %v\n", res.Paused)
	if res.Requested != res.Paused {
		fmt.Fprintln(os.Stderr, "ic10c: warning: the game did not change its pause state "+
			"(only the host of a single-player or client-less server can pause)")
	}
	return 0
}

// benchPauseForRun pauses the world unless it already is, and returns a function
// that restores the previous state. Stepping with a paused world keeps the run
// deterministic; a pause that does not take effect is an error, not a warning
// (review B23).
func benchPauseForRun(c *testbench.Client) (func(), error) {
	resume, err := c.PauseForRun()
	if err != nil {
		return func() {}, err
	}
	return func() {
		if err := resume(); err != nil {
			fmt.Fprintln(os.Stderr, "ic10c: warning: could not unpause the game:", err)
		}
	}, nil
}

func benchRun(addr, file string, chip any, stableIns, nanSafe bool, libDirs []string, lim limitArgs, diff, allowRigDrift, asJSON bool) int {
	if file == "" {
		fmt.Fprintln(os.Stderr, cli.UsageLine(lang, "testbench"))
		return 2
	}
	sc, err := testbench.LoadScenario(file)
	if err != nil {
		fmt.Fprintln(os.Stderr, "ic10c:", err)
		return 2
	}

	// Scenario args are build flags; command-line limits/lib dirs also apply.
	opts, err := benchOptions(sc.Args, lim, libDirs)
	if err != nil {
		fmt.Fprintln(os.Stderr, "ic10c:", err)
		return 2
	}
	opts.StableInsOrder = opts.StableInsOrder || stableIns
	opts.NaNSafe = opts.NaNSafe || nanSafe
	prog := sc.Program
	if !filepath.IsAbs(prog) {
		prog = filepath.Join(filepath.Dir(file), prog)
	}
	// The CLI --chip overrides the scenario's selector.
	if chip != nil {
		if b, err := json.Marshal(chip); err == nil {
			sc.Chip = b
		}
	}
	code, loaders, rc := benchCompileOpts(prog, opts)
	if rc != 0 {
		return rc
	}

	c, rc := benchDial(addr)
	if c == nil {
		return rc
	}
	defer c.Close()

	// A testbench wants control over ticks: pause the world for the run (the
	// chip is stepped with ProgrammableChip.Execute). PauseForRun restores the
	// previous pause state on return (a no-op if the world was already paused).
	resume, perr := benchPauseForRun(c)
	if perr != nil {
		fmt.Fprintln(os.Stderr, "ic10c:", perr)
		return 2
	}
	defer resume()

	rep, err := (&testbench.Runner{C: c, Code: code, Loaders: loaders, AllowRigDrift: allowRigDrift,
		Reset: sc.Reset != nil && *sc.Reset, CaptureWrites: diff}).Run(sc)
	if err != nil {
		// Setup failed (push did not compile, the connection dropped): that is
		// an environment failure, not a failing assertion (review B28).
		fmt.Fprintln(os.Stderr, "ic10c:", err)
		return 2
	}

	var vmReport *testbench.Report
	var diffRes *DiffResult
	vmErr := ""
	if diff {
		vmReport, err = benchDiff(sc, code, loaders)
		if err != nil {
			vmErr = err.Error()
			fmt.Fprintln(os.Stderr, "ic10c: vm diff:", err)
		} else {
			diffRes = compareReportsWithScenario(sc, rep, vmReport)
		}
	}

	if asJSON {
		if diff {
			printJSON(&runDiffJSON{Report: rep, VM: vmReport, Diff: diffRes, VMError: vmErr})
		} else {
			printJSON(rep)
		}
	} else {
		fmt.Println(rep.String())
		if diff {
			fmt.Println()
			fmt.Println("VM report:")
			if vmErr != "" {
				fmt.Println("  (VM run failed: " + vmErr + ")")
			} else if vmReport != nil {
				fmt.Println(vmReport.String())
			}
			fmt.Println()
			if diffRes != nil {
				fmt.Println(diffRes.String())
			} else {
				fmt.Println("REAL vs VM: no comparison (the VM run failed)")
			}
		}
	}
	return benchRunExit(rep, diff, vmReport, diffRes, vmErr)
}

// runDiffJSON keeps the real Report's fields at the top level
// (cases/passed/failed/envFailed) for scripts written before --diff added live
// comparison, while adding the VM report and the structured comparison under
// vm/diff.
type runDiffJSON struct {
	*testbench.Report
	VM      *testbench.Report `json:"vm,omitempty"`
	Diff    *DiffResult       `json:"diff,omitempty"`
	VMError string            `json:"vmError,omitempty"`
}

// benchRunExit maps a real report and optional diff result to the CLI exit code:
// 2 for an environment/setup failure, 1 for a failing real assertion or any
// VM/diff mismatch (including a VM run that could not complete), else 0.
func benchRunExit(rep *testbench.Report, diff bool, vmReport *testbench.Report, diffRes *DiffResult, vmErr string) int {
	if rep == nil {
		return 2
	}
	if !rep.OK() {
		if rep.EnvFailed > 0 {
			return 2
		}
		return 1
	}
	if diff {
		if vmErr != "" || vmReport == nil || !vmReport.OK() || diffRes == nil || !diffRes.Matched {
			return 1
		}
	}
	return 0
}

func benchWatch(addr string, chip any, interval, count int, asJSON bool) int {
	c, rc := benchDial(addr)
	if c == nil {
		return rc
	}
	defer c.Close()
	var res struct {
		Watching bool `json:"watching"`
	}
	if err := c.CallInto("watch", map[string]any{"on": true, "intervalMs": interval, "chip": chip}, &res); err != nil {
		fmt.Fprintln(os.Stderr, "ic10c:", err)
		return 1
	}
	fmt.Fprintln(os.Stderr, "watching (Ctrl+C to stop)")
	n := 0
	for raw := range c.Events() {
		var ev struct {
			Event string          `json:"event"`
			Seq   int             `json:"seq"`
			State json.RawMessage `json:"state"`
		}
		if json.Unmarshal(raw, &ev) != nil || ev.Event != "state" {
			continue
		}
		if asJSON {
			fmt.Println(string(raw))
		} else {
			fmt.Printf("seq %d: %s\n", ev.Seq, summarizeState(ev.State))
		}
		n++
		if count > 0 && n >= count {
			break
		}
	}
	return 0
}

// benchCompileOpts compiles a .icg with the given options.
func benchCompileOpts(file string, opts ic10.Options) (string, []string, int) {
	res, rc := benchCompileResult(file, opts)
	if rc != 0 {
		return "", nil, rc
	}
	return res.Code, res.Loaders, 0
}

func benchCompileResult(file string, opts ic10.Options) (ic10.Result, int) {
	data, err := os.ReadFile(file)
	if err != nil {
		fmt.Fprintln(os.Stderr, "ic10c:", err)
		return ic10.Result{}, 2
	}
	ic10Hint(file)
	opts.Imports = true
	compiled, diags, err := ic10.CompileResult(file, data, opts)
	if rc := report(source.NewFile(file, data), diags); rc != 0 {
		return ic10.Result{}, rc
	}
	if err != nil {
		fmt.Fprintln(os.Stderr, "ic10c:", err)
		return ic10.Result{}, 1
	}
	return compiled, 0
}

// benchOptions maps the build flags allowed in a scenario's "args".
func benchOptions(flags []string, lim limitArgs, libDirs []string) (ic10.Options, error) {
	opts := ic10.Options{
		MaxLines:   lim.lines,
		MaxBytes:   lim.bytes,
		MaxLineLen: lim.line,
		Imports:    true,
		LibDirs:    libDirs,
	}
	for i := 0; i < len(flags); i++ {
		switch a := flags[i]; {
		case a == "--stable-ins":
			opts.StableInsOrder = true
		case a == "--nan-safe":
			opts.NaNSafe = true
		case a == "--rel-jump":
			opts.RelJump = true
		case a == "--legacy-by-id":
			opts.LegacyByID = true
		case a == "--jump-table":
			opts.JumpTable = true
		case a == "--auto-table":
			opts.AutoTable = true
		case a == "--fast":
			opts.Fast = true
		case a == "--unsafe":
			opts.Unsafe = true
		case a == "--redundant-device-writes":
			opts.RedundantDeviceWrites = true
		case a == "--merge-renamed-tails":
			opts.MergeRenamedTails = true
		case a == "--extract-setup":
			opts.ExtractSetup = true
		case a == "--data-layout" && i+1 < len(flags):
			opts.DataLayout = flags[i+1]
			i++
		case strings.HasPrefix(a, "--data-layout="):
			opts.DataLayout = strings.TrimPrefix(a, "--data-layout=")
		case a == "--data-access" && i+1 < len(flags):
			opts.DataAccessStack = flags[i+1] == "stack"
			i++
		case strings.HasPrefix(a, "--data-access="):
			opts.DataAccessStack = strings.TrimPrefix(a, "--data-access=") == "stack"
		case a == "--lib" && i+1 < len(flags):
			opts.LibDirs = append(opts.LibDirs, flags[i+1])
			i++
		case strings.HasPrefix(a, "--lib="):
			opts.LibDirs = append(opts.LibDirs, strings.TrimPrefix(a, "--lib="))
		default:
			return opts, fmt.Errorf("scenario args: unsupported flag %q", a)
		}
	}
	return opts, nil
}

// benchDiff runs the scenario in the built-in VM and reports its expectations
// plus each case's write sequence. Ticks are modelled the way the game does
// them: Execute runs up to 128 instructions per tick, and a program that yields
// once per loop advances one tick per iteration. VM writes come from
// Machine.OnWrite (logic writes) and Machine.OnSlotWrite (slot writes).
func benchDiff(sc *testbench.Scenario, code string, loaders []string) (*testbench.Report, error) {
	m := vm.New()
	for _, chunk := range loaders {
		if err := m.Load(chunk); err != nil {
			return nil, err
		}
		m.Run(strings.Count(chunk, "\n") + 1)
	}
	if err := m.Load(code); err != nil {
		return nil, err
	}
	rep := &testbench.Report{}
	reset := sc.Reset != nil && *sc.Reset
	first := true
	for _, cs := range sc.Cases {
		if reset && !first {
			m.Reset()
		}
		first = false
		res := testbench.CaseResult{Name: cs.Name, Passed: true}
		for k, v := range cs.Set {
			port, logic, slot, err := testbench.SplitKeySlot(k)
			if err != nil {
				return nil, err
			}
			if slot != nil {
				m.SetSlot(port, *slot, logic, v)
			} else {
				m.Set(port, logic, v)
			}
		}
		m.OnWrite = func(dev, logic string, v float64) {
			val := testbench.Num(v)
			res.Writes = append(res.Writes, testbench.WriteRecord{
				Port: dev, Device: dev, Logic: logic, Slot: -1, Value: &val,
			})
		}
		m.OnSlotWrite = func(dev, logic string, slot int, v float64) {
			val := testbench.Num(v)
			res.Writes = append(res.Writes, testbench.WriteRecord{
				Port: dev, Device: dev, Logic: logic, Slot: slot, Value: &val,
			})
		}
		if cs.Run > 0 {
			if err := m.RunTicks(cs.Run); err != nil && err != vm.ErrStepLimit {
				m.OnWrite = nil
				m.OnSlotWrite = nil
				return nil, err
			}
		}
		m.OnWrite = nil
		m.OnSlotWrite = nil
		for k, want := range cs.Expect {
			port, logic, slot, err := testbench.SplitKeySlot(k)
			if err != nil {
				return nil, err
			}
			var got float64
			if slot != nil {
				got = m.GetSlot(port, *slot, logic)
			} else {
				got = m.Device(port).Values[logic]
			}
			if !testbench.CloseEnough(want, got) {
				res.Failures = append(res.Failures, testbench.Failure{
					Key: k, Want: testbench.FormatNum(want), Got: testbench.FormatNum(got),
				})
			}
		}
		for k, want := range cs.ExpectReg {
			got, ok := vmRegister(m, k)
			if !ok {
				res.Failures = append(res.Failures, testbench.Failure{
					Key: k, Want: testbench.FormatNum(want), Got: "?",
				})
			} else if !testbench.CloseEnough(want, got) {
				res.Failures = append(res.Failures, testbench.Failure{
					Key: k, Want: testbench.FormatNum(want), Got: testbench.FormatNum(got),
				})
			}
		}
		res.Passed = len(res.Failures) == 0
		rep.Cases = append(rep.Cases, res)
		if res.Passed {
			rep.Passed++
		} else {
			rep.Failed++
		}
	}
	return rep, nil
}

// vmRegister reads a chip register by the name the scenario uses. The VM keeps
// ra/sp in the fixed register file indices after r0..r15.
func vmRegister(m *vm.Machine, name string) (float64, bool) {
	switch strings.ToLower(strings.TrimSpace(name)) {
	case "ra":
		return m.Regs[16], true
	case "sp":
		return m.Regs[17], true
	}
	low := strings.ToLower(strings.TrimSpace(name))
	if len(low) >= 2 && low[0] == 'r' {
		if n, err := strconv.Atoi(low[1:]); err == nil && n >= 0 && n < 16 {
			return m.Regs[n], true
		}
	}
	return 0, false
}

// WriteMismatch is one difference between the real and VM write sequences.
type WriteMismatch struct {
	Case    string                 `json:"case,omitempty"`
	Index   int                    `json:"index"`
	Kind    string                 `json:"kind"` // real-only, vm-only, write-diff
	Message string                 `json:"message"`
	Real    *testbench.WriteRecord `json:"real,omitempty"`
	VM      *testbench.WriteRecord `json:"vm,omitempty"`
}

// CaseDiff is the REAL vs VM comparison for one scenario case.
type CaseDiff struct {
	Name            string                  `json:"name"`
	RealPassed      bool                    `json:"realPassed"`
	VMPassed        bool                    `json:"vmPassed"`
	RealFailures    []testbench.Failure     `json:"realFailures,omitempty"`
	VMFailures      []testbench.Failure     `json:"vmFailures,omitempty"`
	RealErr         string                  `json:"realError,omitempty"`
	VMErr           string                  `json:"vmError,omitempty"`
	AssertionsMatch bool                    `json:"assertionsMatch"`
	WritesMatch     bool                    `json:"writesMatch"`
	RealWrites      []testbench.WriteRecord `json:"realWrites,omitempty"`
	VMWrites        []testbench.WriteRecord `json:"vmWrites,omitempty"`
	WriteMismatches []WriteMismatch         `json:"writeMismatches,omitempty"`
	Mismatches      []string                `json:"mismatches,omitempty"`
}

// DiffResult is the full real-machine vs VM comparison.
type DiffResult struct {
	Matched             bool       `json:"matched"`
	Cases               []CaseDiff `json:"cases"`
	MismatchedCases     int        `json:"mismatchedCases"`
	AssertionMismatches int        `json:"assertionMismatches"`
	WriteMismatches     int        `json:"writeMismatches"`
}

// String renders the REAL vs VM section: a one-line clean summary or every
// differing case with its assertion and write mismatches.
func (d *DiffResult) String() string {
	if d == nil {
		return "REAL vs VM: no comparison"
	}
	var b strings.Builder
	if d.Matched {
		fmt.Fprintf(&b, "REAL vs VM: match (%d case(s), assertions and write traces agree)", len(d.Cases))
		return b.String()
	}
	fmt.Fprintf(&b, "REAL vs VM: %d/%d case(s) differ (%d assertion mismatch(es), %d write mismatch(es))",
		d.MismatchedCases, len(d.Cases), d.AssertionMismatches, d.WriteMismatches)
	for _, c := range d.Cases {
		if c.AssertionsMatch && c.WritesMatch {
			continue
		}
		fmt.Fprintf(&b, "\n✗ %s", c.Name)
		for _, m := range c.Mismatches {
			fmt.Fprintf(&b, "\n    %s", m)
		}
	}
	return b.String()
}

// compareReports compares a real report and a VM report per case: pass/fail,
// the failure lists (order-insensitive), and the write sequence.
func compareReports(real, vmRep *testbench.Report) *DiffResult {
	return compareReportsWithScenario(nil, real, vmRep)
}

// compareReportsWithScenario is compareReports with the scenario available so
// each case's `set` values can seed the per-device value state. The game's
// store path does not re-write an unchanged value; seeding from `set` (and
// carrying the state across cases) lets the VM's raw write trace be normalised
// the same way as the real trace.
func compareReportsWithScenario(sc *testbench.Scenario, real, vmRep *testbench.Report) *DiffResult {
	d := &DiffResult{}
	if real == nil || vmRep == nil {
		return d
	}
	stateReal := map[string]testbench.WriteRecord{}
	stateVM := map[string]testbench.WriteRecord{}
	n := len(real.Cases)
	if len(vmRep.Cases) > n {
		n = len(vmRep.Cases)
	}
	d.Matched = true
	for i := 0; i < n; i++ {
		if sc != nil && i < len(sc.Cases) {
			for k, v := range sc.Cases[i].Set {
				port, logic, slot, err := testbench.SplitKeySlot(k)
				if err != nil {
					continue
				}
				val := testbench.Num(v)
				seed := testbench.WriteRecord{Port: port, Logic: logic, Slot: -1, Value: &val}
				if slot != nil {
					seed.Slot = *slot
				}
				stateReal[writeKey(seed)] = seed
				stateVM[writeKey(seed)] = seed
			}
		}
		hasReal := i < len(real.Cases)
		hasVM := i < len(vmRep.Cases)
		var rc, vc testbench.CaseResult
		if hasReal {
			rc = real.Cases[i]
		}
		if hasVM {
			vc = vmRep.Cases[i]
		}
		name := rc.Name
		if name == "" {
			name = vc.Name
		}
		if name == "" {
			name = fmt.Sprintf("case %d", i+1)
		}
		cd := CaseDiff{
			Name:         name,
			RealPassed:   rc.Passed,
			VMPassed:     vc.Passed,
			RealFailures: sortedFailures(rc.Failures),
			VMFailures:   sortedFailures(vc.Failures),
			RealErr:      rc.Err,
			VMErr:        vc.Err,
		}
		switch {
		case !hasReal:
			cd.AssertionsMatch = false
			cd.Mismatches = append(cd.Mismatches, "case missing from real report")
		case !hasVM:
			cd.AssertionsMatch = false
			cd.Mismatches = append(cd.Mismatches, "case missing from VM report")
		default:
			cd.AssertionsMatch = rc.Passed == vc.Passed && failuresEqual(rc.Failures, vc.Failures)
			if rc.Passed != vc.Passed {
				cd.Mismatches = append(cd.Mismatches,
					fmt.Sprintf("pass/fail differs: real=%v vm=%v", rc.Passed, vc.Passed))
			}
			if !failuresEqual(rc.Failures, vc.Failures) {
				cd.Mismatches = append(cd.Mismatches,
					fmt.Sprintf("failures differ: real=[%s] vm=[%s]",
						formatFailures(rc.Failures), formatFailures(vc.Failures)))
			}
		}
		if !cd.AssertionsMatch {
			d.AssertionMismatches++
		}
		if hasReal && hasVM {
			rw := collapseWritesWithState(rc.Writes, stateReal)
			vw := collapseWritesWithState(vc.Writes, stateVM)
			compareWriteSequences(&cd, rw, vw)
			d.WriteMismatches += len(cd.WriteMismatches)
		} else {
			cd.WritesMatch = false
		}
		if !cd.AssertionsMatch || !cd.WritesMatch {
			d.Matched = false
			d.MismatchedCases++
		}
		d.Cases = append(d.Cases, cd)
	}
	return d
}

// collapseRepeatedWrites drops writes that repeat the previous value for the
// same target/logic/slot. The game's IC10 store path does not re-write a logic
// value that is already equal (observed on a real LED: writing 205 every loop
// records once), while the VM's OnWrite hook records every store instruction.
// Normalising both sides keeps the diff about actual state transitions.
func writeKey(w testbench.WriteRecord) string {
	return writeTarget(w) + "\x00" + w.Logic + "\x00" + strconv.Itoa(w.Slot)
}

func collapseRepeatedWrites(ws []testbench.WriteRecord) []testbench.WriteRecord {
	if len(ws) < 2 {
		return ws
	}
	return collapseWritesWithState(ws, map[string]testbench.WriteRecord{})
}

func collapseWritesWithState(ws []testbench.WriteRecord, state map[string]testbench.WriteRecord) []testbench.WriteRecord {
	out := make([]testbench.WriteRecord, 0, len(ws))
	for _, w := range ws {
		key := writeKey(w)
		if prev, ok := state[key]; ok && sameWriteValue(prev.Value, w.Value) {
			continue
		}
		state[key] = w
		out = append(out, w)
	}
	return out
}

func compareWriteSequences(cd *CaseDiff, rw, vw []testbench.WriteRecord) {
	rw = collapseRepeatedWrites(rw)
	vw = collapseRepeatedWrites(vw)
	cd.RealWrites = rw
	cd.VMWrites = vw
	cd.WritesMatch = true
	n := len(rw)
	if len(vw) > n {
		n = len(vw)
	}
	for i := 0; i < n; i++ {
		switch {
		case i >= len(rw):
			v := vw[i]
			cd.WriteMismatches = append(cd.WriteMismatches, WriteMismatch{
				Case: cd.Name, Index: i, Kind: "vm-only", VM: &v,
				Message: fmt.Sprintf("VM wrote %s at #%d but real did not", formatWrite(v), i),
			})
		case i >= len(vw):
			r := rw[i]
			cd.WriteMismatches = append(cd.WriteMismatches, WriteMismatch{
				Case: cd.Name, Index: i, Kind: "real-only", Real: &r,
				Message: fmt.Sprintf("real wrote %s at #%d but VM did not", formatWrite(r), i),
			})
		default:
			r, v := rw[i], vw[i]
			if msg := compareWrite(r, v); msg != "" {
				cd.WriteMismatches = append(cd.WriteMismatches, WriteMismatch{
					Case: cd.Name, Index: i, Kind: "write-diff", Real: &r, VM: &v, Message: msg,
				})
			}
		}
	}
	if len(cd.WriteMismatches) > 0 {
		cd.WritesMatch = false
		for _, wm := range cd.WriteMismatches {
			cd.Mismatches = append(cd.Mismatches, fmt.Sprintf("write #%d: %s", wm.Index, wm.Message))
		}
	}
}

func compareWrite(r, v testbench.WriteRecord) string {
	var parts []string
	if rt, vt := writeTarget(r), writeTarget(v); rt != vt {
		parts = append(parts, fmt.Sprintf("target real %q vs vm %q", rt, vt))
	}
	if r.Logic != v.Logic {
		parts = append(parts, fmt.Sprintf("logic real %q vs vm %q", r.Logic, v.Logic))
	}
	if r.Slot != v.Slot {
		parts = append(parts, fmt.Sprintf("slot real %d vs vm %d", r.Slot, v.Slot))
	}
	if !sameWriteValue(r.Value, v.Value) {
		parts = append(parts, fmt.Sprintf("value real %s vs vm %s", writeValue(r), writeValue(v)))
	}
	if len(parts) == 0 {
		return ""
	}
	return fmt.Sprintf("real %s vs vm %s (%s)", formatWrite(r), formatWrite(v), strings.Join(parts, ", "))
}

func writeTarget(w testbench.WriteRecord) string {
	s := w.Port
	if s == "" {
		s = w.Device
	}
	return strings.ToLower(strings.TrimSpace(s))
}

func writeValue(w testbench.WriteRecord) string {
	if w.Value == nil {
		return "null"
	}
	return w.Value.String()
}

func formatWrite(w testbench.WriteRecord) string {
	target := writeTarget(w)
	if target == "" {
		target = "?"
	}
	logic := w.Logic
	if w.Slot >= 0 {
		logic = fmt.Sprintf("slot[%d].%s", w.Slot, w.Logic)
	}
	return fmt.Sprintf("%s.%s=%s", target, logic, writeValue(w))
}

func sameWriteValue(a, b *testbench.Num) bool {
	if a == nil || b == nil {
		return a == nil && b == nil
	}
	av, bv := float64(*a), float64(*b)
	if math.IsNaN(av) && math.IsNaN(bv) {
		return true
	}
	if math.IsInf(av, 0) || math.IsInf(bv, 0) {
		return av == bv
	}
	return testbench.CloseEnough(av, bv) || testbench.CloseEnough(bv, av)
}

func sortedFailures(fs []testbench.Failure) []testbench.Failure {
	if len(fs) == 0 {
		return nil
	}
	out := append([]testbench.Failure(nil), fs...)
	sort.Slice(out, func(i, j int) bool {
		if out[i].Key != out[j].Key {
			return out[i].Key < out[j].Key
		}
		if out[i].Want != out[j].Want {
			return out[i].Want < out[j].Want
		}
		return out[i].Got < out[j].Got
	})
	return out
}

func failuresEqual(a, b []testbench.Failure) bool {
	sa, sb := sortedFailures(a), sortedFailures(b)
	if len(sa) != len(sb) {
		return false
	}
	for i := range sa {
		if sa[i] != sb[i] {
			return false
		}
	}
	return true
}

func formatFailures(fs []testbench.Failure) string {
	sf := sortedFailures(fs)
	parts := make([]string, 0, len(sf))
	for _, f := range sf {
		parts = append(parts, fmt.Sprintf("%s: want %s, got %s", f.Key, f.Want, f.Got))
	}
	return strings.Join(parts, "; ")
}

// parseWrite parses `set` operands: dN.Logic=value, id:N.Logic=value,
// db.Logic=value (optionally dN:conn/id:N:conn), and the slot forms
// dN.slot[i].Logic=value, db.slot[i].Logic=value and id:N.slot[i].Logic=value.
func parseWrite(s string) (testbench.DeviceWrite, bool) {
	eq := strings.IndexByte(s, '=')
	if eq <= 0 {
		return testbench.DeviceWrite{}, false
	}
	v, err := strconv.ParseFloat(strings.TrimSpace(s[eq+1:]), 64)
	if err != nil {
		return testbench.DeviceWrite{}, false
	}
	key := s[:eq]
	var (
		devicePart string
		logic      string
		slot       *int
	)
	if idx := strings.Index(strings.ToLower(key), ".slot["); idx >= 0 {
		devicePart = key[:idx]
		rest := key[idx+len(".slot["):]
		close := strings.IndexByte(rest, ']')
		if close <= 0 {
			return testbench.DeviceWrite{}, false
		}
		n, err := strconv.Atoi(rest[:close])
		if err != nil || n < 0 {
			return testbench.DeviceWrite{}, false
		}
		tail := rest[close+1:]
		if len(tail) < 2 || tail[0] != '.' || tail[1:] == "" {
			return testbench.DeviceWrite{}, false
		}
		logic = tail[1:]
		slot = &n
	} else {
		dot := strings.IndexByte(key, '.')
		if dot <= 0 || dot == len(key)-1 {
			return testbench.DeviceWrite{}, false
		}
		devicePart = key[:dot]
		logic = key[dot+1:]
	}
	port, id, conn, ok := parseWriteTarget(devicePart)
	if !ok {
		return testbench.DeviceWrite{}, false
	}
	return testbench.DeviceWrite{Port: port, ID: id, Conn: conn, Logic: logic, Slot: slot, Value: v}, true
}

func parseWriteTarget(part string) (port string, id *int, conn *int, ok bool) {
	if part == "" {
		return "", nil, nil, false
	}
	if len(part) >= 3 && strings.EqualFold(part[:3], "id:") {
		rest := part[3:]
		if c := strings.IndexByte(rest, ':'); c >= 0 { // id:N:conn
			n, err := strconv.Atoi(rest[c+1:])
			if err != nil || n < 0 {
				return "", nil, nil, false
			}
			conn = &n
			rest = rest[:c]
		}
		n, err := strconv.Atoi(rest)
		if err != nil || n < 0 {
			return "", nil, nil, false
		}
		return "", &n, conn, true
	}
	if strings.ContainsAny(part, " \t") || strings.Contains(part, ".") {
		return "", nil, nil, false
	}
	if part[0] != 'd' && part[0] != 'D' {
		part = "d" + part
	}
	return part, nil, nil, true
}

func chipName(c testbench.Chip) string {
	if c.Name != "" {
		return c.Name
	}
	if c.Prefab != "" {
		return c.Prefab
	}
	return fmt.Sprintf("chip#%d", c.Index)
}

func formatRegisters(r map[string]*testbench.Num) string {
	order := []string{"r0", "r1", "r2", "r3", "r4", "r5", "r6", "r7",
		"r8", "r9", "r10", "r11", "r12", "r13", "r14", "r15", "ra", "sp"}
	var b strings.Builder
	for _, k := range order {
		if v, ok := r[k]; ok && v != nil {
			if b.Len() > 0 {
				b.WriteString("  ")
			}
			fmt.Fprintf(&b, "%s=%v", k, *v)
		}
	}
	return b.String()
}

func summarizeState(raw json.RawMessage) string {
	var st testbench.State
	if json.Unmarshal(raw, &st) != nil {
		return string(raw)
	}
	s := fmt.Sprintf("%s line=%v", chipName(st.Chip), st.Line)
	if len(st.Registers) > 0 {
		s += "  " + formatRegisters(st.Registers)
	}
	return s
}

func printJSON(v any) int {
	data, err := json.Marshal(v)
	if err != nil {
		fmt.Fprintln(os.Stderr, "ic10c:", err)
		return 1
	}
	fmt.Println(string(data))
	return 0
}

// sortStrings is a tiny insertion sort to avoid importing sort in this file.
func sortStrings(s []string) {
	for i := 1; i < len(s); i++ {
		for j := i; j > 0 && s[j] < s[j-1]; j-- {
			s[j], s[j-1] = s[j-1], s[j]
		}
	}
}
