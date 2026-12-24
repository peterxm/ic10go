// Command dumpgameapi reads Stationeers' Assembly-CSharp.dll and prints (or
// checks) the types, fields and methods that the ic10go toolchain depends on.
//
// It is the version-compatibility guard for the in-game mod: run it after a
// Stationeers update to see whether the API the testbench uses still exists.
//
//	go run ./tools/dumpgameapi                 # dump the default types
//	go run ./tools/dumpgameapi ProgrammableChip ILogicable
//	go run ./tools/dumpgameapi -check          # exit 1 if a required member is gone
//
// It is a pure-Go ECMA-335 reader: no .NET SDK, no decompiler, no running game,
// only the DLL. The reader lives in internal/clr and is shared with genenums.
//
// Disclaimer: this is an offline development tool. It only reads a local copy
// of the game assembly to list its API; it does not run inside the game,
// contact any server, or affect a running session. It exists so the ic10go
// toolchain can detect game updates. The in-game testbench mod
// (tools/ingame-testbench), by contrast, can read and write device state and
// load saves — it is meant for single-player/local testing only, and using it
// on a multiplayer server may be considered cheating and is not supported.
package main

import (
	"fmt"
	"os"
	"path/filepath"
	"strings"

	"ic10go/internal/clr"
)

// defaultDLLs are tried when no path is given.
var defaultDLLs = []string{
	"/home/*/.local/share/Steam/steamapps/common/Stationeers/rocketstation_Data/Managed/Assembly-CSharp.dll",
	`C:\Program Files (x86)\Steam\steamapps\common\Stationeers\rocketstation_Data\Managed\Assembly-CSharp.dll`,
}

// defaultQueries are printed when no type filter is given: everything the
// testbench mod touches.
var defaultQueries = []string{"ProgrammableChip", "ICircuitHolder", "CircuitHolders", "ILogicable"}

// required is the API the in-game mod compiles against. Keep it in sync with
// tools/ingame-testbench/GameApi.cs.
var required = []struct {
	Type    string
	Members []string
}{
	{"Assets.Scripts.Objects.Electrical.ProgrammableChip", []string{
		"Execute", "ReadMemory", "WriteMemory", "ClearMemory", "GetStackSize",
		"SetSourceCode", "GetSourceCode", "Reset", "LineNumber", "SendUpdate",
		"GetErrorCode", "CompilationError", "ErrorLineNumberString",
		"_Registers", "_Stack", "_StackPointerIndex", "_ReturnAddressIndex", "_executeIndex",
	}},
	{"Assets.Scripts.Objects.Electrical.ICircuitHolder", []string{
		"GetLogicableFromIndex", "GetLogicableFromId", "GetLogicBindings",
		"SetSourceCode", "GetSourceCode", "Execute",
	}},
	{"Assets.Scripts.Objects.Electrical.CircuitHolders", []string{
		"AllCircuitHolders", "Execute",
	}},
	{"Assets.Scripts.Objects.Pipes.ILogicable", []string{
		"SetLogicValue", "GetLogicValue", "CanLogicWrite", "CanLogicRead",
		"TotalSlots", "GetPrefabHash",
	}},
	{"Assets.Scripts.Objects.Pipes.IConnected", []string{"GetNetwork"}},
	{"Assets.Scripts.Networks.CableNetwork", []string{"ReferenceId", "GetLogicValue"}},
	{"Assets.Scripts.Objects.Motherboards.LogicType", []string{
		"Setting", "On", "Open", "Mode", "Activate", "Lock", "Color", "Channel0",
	}},
	{"Assets.Scripts.Objects.Motherboards.LogicSlotType", nil},
	{"WorldManager", []string{"IsGamePaused", "SetGamePause", "CurrentWorldName"}},
	{"Assets.Scripts.GameManager", []string{"GetGameVersion", "GameState", "RunSimulation"}},
	{"Assets.Scripts.Objects.Thing", []string{
		"PrefabName", "ReferenceId", "_customName", "CustomName", "DisplayName",
		"Transform", "Interactables", "Powered", "PoweredValue",
	}},
	{"Assets.Scripts.Objects.Entities.Human", []string{
		"LocalHuman", "AllHumans",
	}},
	{"Assets.Scripts.Objects.Items.Brain", []string{
		"PlayerBrains", "ParentHuman", "IsOnline", "SteamName", "TrackableName",
	}},
	{"Assets.Scripts.DynamicBodyBag", []string{
		"AllBodyBags", "PlayersDisplayName", "Brain",
	}},
	{"Assets.Scripts.Networking.NetworkManager", []string{
		"NetworkState", "IsServer", "IsClient", "CurrentGameSession", "CurrentTransport",
		"SampleConnections", "Instance", "GameSessionList",
		"_hostId", "_hostSteamId", "bHasSteamP2PConnections", "steamLobby",
	}},
	{"Assets.Scripts.Networking.NetworkState", []string{"Online"}},
	{"GameSession", []string{
		"SessionId", "Name", "Password", "Version", "Address", "Port",
		"Players", "MaxPlayers", "UpTime", "MapName", "Latency", "SteamId",
	}},
	{"ServerListManager", []string{"TargetServerItem", "_selectedSession"}},
	{"Assets.Scripts.NetworkClient", []string{"Interact", "SendToServer"}},
	{"Assets.Scripts.Networking.SetLogicFromClient", []string{"LogicId", "LogicType", "Value"}},
	{"Assets.Scripts.UI.InputSourceCode", []string{"Instance", "PauseGameToggle"}},
	{"Assets.Scripts.Objects.Interactable", []string{"Action"}},
	{"Assets.Scripts.Objects.InteractableType", []string{"Open", "Mode", "Activate", "Lock", "OnOff", "Color"}},
	{"Assets.Scripts.Objects.Slot", []string{"Occupant", "Get"}},
}

func main() {
	if err := run(os.Args[1:]); err != nil {
		fmt.Fprintln(os.Stderr, "dumpgameapi:", err)
		os.Exit(1)
	}
}

func run(args []string) error {
	check := false
	var rest []string
	for _, a := range args {
		if a == "-check" || a == "--check" {
			check = true
		} else {
			rest = append(rest, a)
		}
	}

	dll := ""
	if len(rest) > 0 && strings.HasSuffix(strings.ToLower(rest[0]), ".dll") {
		dll, rest = rest[0], rest[1:]
	}
	if dll == "" {
		var err error
		if dll, err = findDLL(); err != nil {
			return err
		}
	}

	f, err := clr.Open(dll)
	if err != nil {
		return err
	}
	fmt.Printf("assembly %s\n", dll)

	if check {
		return runCheck(f)
	}
	queries := rest
	if len(queries) == 0 {
		queries = defaultQueries
	}
	for i := 1; i <= f.TypeCount(); i++ {
		full, err := f.FullTypeName(i)
		if err != nil || !matches(full, queries) {
			continue
		}
		dumpType(f, i, full)
	}
	return nil
}

func runCheck(f *clr.File) error {
	missing := 0
	for _, req := range required {
		idx := findType(f, req.Type)
		if idx < 0 {
			fmt.Printf("  MISSING type %s\n", req.Type)
			missing++
			continue
		}
		fields, methods, err := f.Members(idx)
		if err != nil {
			return err
		}
		names := map[string]bool{}
		for _, fl := range fields {
			names[fl.Name] = true
		}
		for _, m := range methods {
			names[m.Name] = true
		}
		for _, want := range req.Members {
			if !hasMember(names, want) {
				fmt.Printf("  MISSING %s.%s\n", req.Type, want)
				missing++
			}
		}
	}
	if missing > 0 {
		fmt.Printf("\n%d member(s) missing — the game API changed; update tools/ingame-testbench/GameApi.cs\n", missing)
		os.Exit(1)
	}
	fmt.Printf("game API OK: %d types present\n", len(required))
	return nil
}

func hasMember(names map[string]bool, want string) bool {
	return names[want] || names["get_"+want] || names["set_"+want]
}

func findType(f *clr.File, full string) int {
	for i := 1; i <= f.TypeCount(); i++ {
		name, err := f.FullTypeName(i)
		if err == nil && name == full {
			return i
		}
	}
	return -1
}

func dumpType(f *clr.File, i int, full string) {
	fields, methods, err := f.Members(i)
	if err != nil {
		return
	}
	fmt.Printf("\n=== %s : %s ===\n", full, f.BaseName(i))
	for _, fl := range fields {
		fmt.Printf("  field  %-40s flags=%#04x sig=%s\n", fl.Name, fl.Flags, fl.Signature)
	}
	for _, m := range methods {
		fmt.Printf("  method %-40s flags=%#04x params=%v sig=%s\n", m.Name, m.Flags, m.Params, m.Signature)
	}
}

func matches(full string, queries []string) bool {
	for _, q := range queries {
		if strings.Contains(full, q) {
			return true
		}
	}
	return false
}

func findDLL() (string, error) {
	for _, p := range defaultDLLs {
		if matches, _ := filepath.Glob(p); len(matches) > 0 {
			return matches[0], nil
		}
	}
	return "", fmt.Errorf("no Assembly-CSharp.dll found; pass its path as the first argument")
}
