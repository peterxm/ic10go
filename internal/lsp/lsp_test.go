package lsp

import (
	"bytes"
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"ic10go/internal/builtin"
)

func frame(body string) string {
	return fmt.Sprintf("Content-Length: %d\r\n\r\n%s", len(body), body)
}

func runServer(t *testing.T, messages ...string) string {
	t.Helper()
	input := strings.Join(messages, "")
	var out bytes.Buffer
	if err := New().Run(strings.NewReader(input), &out); err != nil {
		t.Fatalf("server: %v", err)
	}
	return out.String()
}

func TestDiagnostics(t *testing.T) {
	out := runServer(t,
		frame(`{"jsonrpc":"2.0","id":1,"method":"initialize","params":{}}`),
		frame(`{"jsonrpc":"2.0","method":"textDocument/didOpen","params":{"textDocument":{"uri":"test.icg","text":"func main() { x := foo }"}}}`),
		frame(`{"jsonrpc":"2.0","id":2,"method":"shutdown"}`),
	)
	if !strings.Contains(out, "publishDiagnostics") {
		t.Errorf("no diagnostics published:\n%s", out)
	}
	if !strings.Contains(out, "undefined variable") {
		t.Errorf("expected an undefined variable diagnostic:\n%s", out)
	}
}

// A native IC10 buffer opened without a .ic/.ic10 path (e.g. the untitled
// document `icg.bench.pull` creates) must be classified by its language id, not
// compiled as .icg.
// An overrunning loop that cuts several tick segments must be reported once,
// not once per segment.
func TestTickBudgetDedup(t *testing.T) {
	var b strings.Builder
	b.WriteString("move r0 0\n") // 0
	b.WriteString("loop:\n")     // 1 (label)
	for i := 0; i < 140; i++ {
		b.WriteString("add r0 r0 1\n") // 2..141 (header = 2)
	}
	b.WriteString("yield\n")  // 142
	b.WriteString("j loop\n") // 143
	src := b.String()
	units := []tickUnit{{code: src, lineMap: identityLineMap(src)}}
	diags := tickDiagnostics(units, "file:///t.ic", true)
	if len(diags) != 1 {
		t.Fatalf("tick-budget diagnostics = %d, want 1 (deduped by dominant loop): %+v", len(diags), diags)
	}
	if diags[0].Code != "tick-budget" {
		t.Fatalf("code = %q, want tick-budget", diags[0].Code)
	}
}

// A tick body that is too long but is not dominated by a loop (the whole body
// exceeds the budget) must still be reported, worded as "this tick body" rather
// than "the loop", and linked to the cross-tick loop it belongs to.
func TestTickBudgetTickBody(t *testing.T) {
	var b strings.Builder
	b.WriteString("yield\n") // 0 (the loop header: the body spans ticks)
	for i := 0; i < 140; i++ {
		b.WriteString("s d0 Setting 1\n") // 1..140
	}
	b.WriteString("j 0\n") // 141
	src := b.String()
	units := []tickUnit{{code: src, lineMap: identityLineMap(src)}}
	diags := tickDiagnostics(units, "file:///t.ic", true)
	if len(diags) != 1 {
		t.Fatalf("tick-budget diagnostics = %d, want 1: %+v", len(diags), diags)
	}
	d := diags[0]
	if d.Code != "tick-budget" {
		t.Fatalf("code = %q, want tick-budget", d.Code)
	}
	if !strings.Contains(d.Message, "tick 体") {
		t.Errorf("a body-only overrun should say 'tick 体', not '循环':\n%s", d.Message)
	}
	if !strings.Contains(d.Message, "跨 tick 循环") {
		t.Errorf("message should name the cross-tick loop:\n%s", d.Message)
	}
	if len(d.RelatedInformation) == 0 {
		t.Errorf("expected a related-information link to the cross-tick loop:\n%s", d.Message)
	}
}

func TestNativeUntitledUsesLanguageID(t *testing.T) {
	src := "define STACKER HASH(\"StructureStackerReverse\")\n" +
		"setup:\n" +
		"lb r0 HASH(\"StructureAutolathe\") ReferenceId Average\n" +
		"yield\n"
	out := runServer(t,
		frame(`{"jsonrpc":"2.0","id":1,"method":"initialize","params":{}}`),
		frame(`{"jsonrpc":"2.0","method":"textDocument/didOpen","params":{"textDocument":{"uri":"untitled:Untitled-1","languageId":"ic10","text":`+jsonString(src)+`}}}`),
		frame(`{"jsonrpc":"2.0","id":2,"method":"shutdown"}`),
	)
	if strings.Contains(out, "expected declaration") {
		t.Errorf("native untitled document was parsed as .icg:\n%s", out)
	}
}

func TestDiagnosticCode(t *testing.T) {
	out := runServer(t,
		frame(`{"jsonrpc":"2.0","id":1,"method":"initialize","params":{}}`),
		frame(`{"jsonrpc":"2.0","method":"textDocument/didOpen","params":{"textDocument":{"uri":"c.icg","text":"func main() { x := d0.NotARealType }"}}}`),
		frame(`{"jsonrpc":"2.0","id":2,"method":"shutdown"}`),
	)
	if !strings.Contains(out, "unknown-logic-type") {
		t.Errorf("diagnostic code not published:\n%s", out)
	}
}

func TestDocumentHighlight(t *testing.T) {
	out := runServer(t,
		frame(`{"jsonrpc":"2.0","id":1,"method":"initialize","params":{}}`),
		frame(`{"jsonrpc":"2.0","method":"textDocument/didOpen","params":{"textDocument":{"uri":"h.icg","text":"func main() { x := 1\n    d0.Setting = x }"}}}`),
		frame(`{"jsonrpc":"2.0","id":2,"method":"textDocument/documentHighlight","params":{"textDocument":{"uri":"h.icg"},"position":{"line":0,"character":14}}}`),
		frame(`{"jsonrpc":"2.0","id":3,"method":"shutdown"}`),
	)
	if !strings.Contains(out, `"kind":1`) {
		t.Errorf("no document highlights returned:\n%s", out)
	}
}

func TestSelectionRange(t *testing.T) {
	out := runServer(t,
		frame(`{"jsonrpc":"2.0","id":1,"method":"initialize","params":{}}`),
		frame(`{"jsonrpc":"2.0","method":"textDocument/didOpen","params":{"textDocument":{"uri":"s.icg","text":"func main() {\n    x := 1\n}"}}}`),
		frame(`{"jsonrpc":"2.0","id":2,"method":"textDocument/selectionRange","params":{"textDocument":{"uri":"s.icg"},"positions":[{"line":1,"character":5}]}}`),
		frame(`{"jsonrpc":"2.0","id":3,"method":"shutdown"}`),
	)
	if !strings.Contains(out, `"parent"`) {
		t.Errorf("selection range has no parent chain:\n%s", out)
	}
}

func TestWorkspaceSymbol(t *testing.T) {
	out := runServer(t,
		frame(`{"jsonrpc":"2.0","id":1,"method":"initialize","params":{}}`),
		frame(`{"jsonrpc":"2.0","method":"textDocument/didOpen","params":{"textDocument":{"uri":"w.icg","text":"func helper() {}\nfunc main() { helper() }"}}}`),
		frame(`{"jsonrpc":"2.0","id":2,"method":"workspace/symbol","params":{"query":"help"}}`),
		frame(`{"jsonrpc":"2.0","id":3,"method":"shutdown"}`),
	)
	if !strings.Contains(out, "helper") {
		t.Errorf("workspace symbol missing:\n%s", out)
	}
}

func TestSemanticTokensRange(t *testing.T) {
	out := runServer(t,
		frame(`{"jsonrpc":"2.0","id":1,"method":"initialize","params":{}}`),
		frame(`{"jsonrpc":"2.0","method":"textDocument/didOpen","params":{"textDocument":{"uri":"t.icg","text":"func main() { d0.On = 1 }"}}}`),
		frame(`{"jsonrpc":"2.0","id":2,"method":"textDocument/semanticTokens/range","params":{"textDocument":{"uri":"t.icg"},"range":{"start":{"line":0,"character":0},"end":{"line":0,"character":22}}}}`),
		frame(`{"jsonrpc":"2.0","id":3,"method":"shutdown"}`),
	)
	if !strings.Contains(out, `"data"`) {
		t.Errorf("no range semantic tokens returned:\n%s", out)
	}
}

func TestCodeLens(t *testing.T) {
	out := runServer(t,
		frame(`{"jsonrpc":"2.0","id":1,"method":"initialize","params":{}}`),
		frame(`{"jsonrpc":"2.0","method":"textDocument/didOpen","params":{"textDocument":{"uri":"l.icg","text":"func main() { yield() }"}}}`),
		frame(`{"jsonrpc":"2.0","id":2,"method":"textDocument/codeLens","params":{"textDocument":{"uri":"l.icg"}}}`),
		frame(`{"jsonrpc":"2.0","id":3,"method":"shutdown"}`),
	)
	if !strings.Contains(out, "icg.compile") {
		t.Errorf("no code lens returned:\n%s", out)
	}
}

func TestDocumentLink(t *testing.T) {
	out := runServer(t,
		frame(`{"jsonrpc":"2.0","id":1,"method":"initialize","params":{}}`),
		frame(`{"jsonrpc":"2.0","method":"textDocument/didOpen","params":{"textDocument":{"uri":"d.icg","text":"data T = [1, 2]\nfunc helper() {}\nfunc main() { d0.Setting = T[0]\n    helper() }"}}}`),
		frame(`{"jsonrpc":"2.0","id":2,"method":"textDocument/documentLink","params":{"textDocument":{"uri":"d.icg"}}}`),
		frame(`{"jsonrpc":"2.0","id":3,"method":"shutdown"}`),
	)
	if !strings.Contains(out, "#L1") || !strings.Contains(out, "#L2") {
		t.Errorf("document links missing:\n%s", out)
	}
}

func TestCompletion(t *testing.T) {
	out := runServer(t,
		frame(`{"jsonrpc":"2.0","id":1,"method":"initialize","params":{}}`),
		frame(`{"jsonrpc":"2.0","id":2,"method":"textDocument/completion","params":{"textDocument":{"uri":"test.icg"},"position":{"line":0,"character":0}}}`),
		frame(`{"jsonrpc":"2.0","id":3,"method":"shutdown"}`),
	)
	for _, want := range []string{"batch", "Temperature", "yield", "d0"} {
		if !strings.Contains(out, want) {
			t.Errorf("completion missing %q:\n%s", want, out)
		}
	}
}

func TestFormatting(t *testing.T) {
	out := runServer(t,
		frame(`{"jsonrpc":"2.0","id":1,"method":"initialize","params":{}}`),
		frame(`{"jsonrpc":"2.0","method":"textDocument/didOpen","params":{"textDocument":{"uri":"f.icg","text":"func main(){d0.On=1}"}}}`),
		frame(`{"jsonrpc":"2.0","id":2,"method":"textDocument/formatting","params":{"textDocument":{"uri":"f.icg"}}}`),
		frame(`{"jsonrpc":"2.0","id":3,"method":"shutdown"}`),
	)
	if !strings.Contains(out, "newText") || !strings.Contains(out, "d0.On = 1") {
		t.Errorf("formatting did not return an edit:\n%s", out)
	}
}

func TestHover(t *testing.T) {
	out := runServer(t,
		frame(`{"jsonrpc":"2.0","id":1,"method":"initialize","params":{}}`),
		frame(`{"jsonrpc":"2.0","method":"textDocument/didOpen","params":{"textDocument":{"uri":"h.icg","text":"func main() { x := d1.Temperature }"}}}`),
		frame(`{"jsonrpc":"2.0","id":2,"method":"textDocument/hover","params":{"textDocument":{"uri":"h.icg"},"position":{"line":0,"character":25}}}`),
		frame(`{"jsonrpc":"2.0","id":3,"method":"shutdown"}`),
	)
	if !strings.Contains(out, "Kelvin") {
		t.Errorf("hover did not describe the logic type:\n%s", out)
	}
}

func TestHoverEnumMember(t *testing.T) {
	out := runServer(t,
		frame(`{"jsonrpc":"2.0","id":1,"method":"initialize","params":{}}`),
		frame(`{"jsonrpc":"2.0","method":"textDocument/didOpen","params":{"textDocument":{"uri":"e.icg","text":"func main() { d0.Color = Color.Purple }"}}}`),
		frame(`{"jsonrpc":"2.0","id":2,"method":"textDocument/hover","params":{"textDocument":{"uri":"e.icg"},"position":{"line":0,"character":33}}}`),
		frame(`{"jsonrpc":"2.0","id":3,"method":"shutdown"}`),
	)
	if !strings.Contains(out, "Color.Purple") || !strings.Contains(out, "11") {
		t.Errorf("hover did not describe the enum member:\n%s", out)
	}
}

func TestHoverBareEnum(t *testing.T) {
	src := "func main() { d0.Setting = Equals }"
	out := runServer(t,
		frame(`{"jsonrpc":"2.0","id":1,"method":"initialize","params":{}}`),
		frame(`{"jsonrpc":"2.0","method":"textDocument/didOpen","params":{"textDocument":{"uri":"be.icg","text":`+jsonString(src)+`}}}`),
		frame(`{"jsonrpc":"2.0","id":2,"method":"textDocument/hover","params":{"textDocument":{"uri":"be.icg"},"position":{"line":0,"character":29}}}`),
		frame(`{"jsonrpc":"2.0","id":3,"method":"shutdown"}`),
	)
	if !strings.Contains(out, "Equals") || !strings.Contains(out, "0") {
		t.Errorf("hover did not describe the bare enum constant:\n%s", out)
	}
}

func TestHoverVariableType(t *testing.T) {
	out := runServer(t,
		frame(`{"jsonrpc":"2.0","id":1,"method":"initialize","params":{}}`),
		frame(`{"jsonrpc":"2.0","method":"textDocument/didOpen","params":{"textDocument":{"uri":"v.icg","text":"func main() {\n    flag := d1.Temperature > 0\n    d0.On = flag\n}"}}}`),
		frame(`{"jsonrpc":"2.0","id":2,"method":"textDocument/hover","params":{"textDocument":{"uri":"v.icg"},"position":{"line":2,"character":13}}}`),
		frame(`{"jsonrpc":"2.0","id":3,"method":"shutdown"}`),
	)
	if !strings.Contains(out, "type: `bool`") {
		t.Errorf("hover did not show the variable type:\n%s", out)
	}
}

func TestPrepareRename(t *testing.T) {
	out := runServer(t,
		frame(`{"jsonrpc":"2.0","id":1,"method":"initialize","params":{}}`),
		frame(`{"jsonrpc":"2.0","method":"textDocument/didOpen","params":{"textDocument":{"uri":"p.icg","text":"func main() { x := 1\n d0.On = x }"}}}`),
		frame(`{"jsonrpc":"2.0","id":2,"method":"textDocument/prepareRename","params":{"textDocument":{"uri":"p.icg"},"position":{"line":0,"character":15}}}`),
		frame(`{"jsonrpc":"2.0","id":3,"method":"shutdown"}`),
	)
	if !strings.Contains(out, `"placeholder":"x"`) {
		t.Errorf("prepareRename did not return the identifier:\n%s", out)
	}
}

func TestDocumentColor(t *testing.T) {
	out := runServer(t,
		frame(`{"jsonrpc":"2.0","id":1,"method":"initialize","params":{}}`),
		frame(`{"jsonrpc":"2.0","method":"textDocument/didOpen","params":{"textDocument":{"uri":"c.icg","text":"func main() { d0.Color = Color.Red }"}}}`),
		frame(`{"jsonrpc":"2.0","id":2,"method":"textDocument/documentColor","params":{"textDocument":{"uri":"c.icg"}}}`),
		frame(`{"jsonrpc":"2.0","id":3,"method":"shutdown"}`),
	)
	if !strings.Contains(out, `"red"`) || !strings.Contains(out, `"green"`) {
		t.Errorf("documentColor did not return a swatch:\n%s", out)
	}
}

func TestInlayTypeHints(t *testing.T) {
	out := runServer(t,
		frame(`{"jsonrpc":"2.0","id":1,"method":"initialize","params":{}}`),
		frame(`{"jsonrpc":"2.0","method":"textDocument/didOpen","params":{"textDocument":{"uri":"ih.icg","text":"func main() { x := d0.Temperature\n d1.On = x > 0 }"}}}`),
		frame(`{"jsonrpc":"2.0","id":2,"method":"textDocument/inlayHint","params":{"textDocument":{"uri":"ih.icg"}}}`),
		frame(`{"jsonrpc":"2.0","id":3,"method":"shutdown"}`),
	)
	if !strings.Contains(out, `": num"`) || !strings.Contains(out, `"kind":2`) {
		t.Errorf("inlay hints did not include the variable type:\n%s", out)
	}
}

func TestDiagnosticCodeDescription(t *testing.T) {
	out := runServer(t,
		frame(`{"jsonrpc":"2.0","id":1,"method":"initialize","params":{}}`),
		frame(`{"jsonrpc":"2.0","method":"textDocument/didOpen","params":{"textDocument":{"uri":"dc.icg","text":"func main() { d0.Bogus = 1 }"}}}`),
		frame(`{"jsonrpc":"2.0","id":2,"method":"shutdown"}`),
	)
	if !strings.Contains(out, `"unknown-logic-type"`) || !strings.Contains(out, `"codeDescription"`) {
		t.Errorf("diagnostic did not carry a code description:\n%s", out)
	}
}

func TestHoverBuiltin(t *testing.T) {
	out := runServer(t,
		frame(`{"jsonrpc":"2.0","id":1,"method":"initialize","params":{}}`),
		frame(`{"jsonrpc":"2.0","method":"textDocument/didOpen","params":{"textDocument":{"uri":"hb.icg","text":"func main() { d0.Setting = sqrt(2) }"}}}`),
		frame(`{"jsonrpc":"2.0","id":2,"method":"textDocument/hover","params":{"textDocument":{"uri":"hb.icg"},"position":{"line":0,"character":27}}}`),
		frame(`{"jsonrpc":"2.0","id":3,"method":"shutdown"}`),
	)
	if !strings.Contains(out, "sqrt(x)") || !strings.Contains(out, "Square root") {
		t.Errorf("hover did not document the builtin:\n%s", out)
	}
}

func TestCompletionDocs(t *testing.T) {
	out := runServer(t,
		frame(`{"jsonrpc":"2.0","id":1,"method":"initialize","params":{}}`),
		frame(`{"jsonrpc":"2.0","method":"textDocument/didOpen","params":{"textDocument":{"uri":"cd.icg","text":"func main() { d0.Setting = sq"}}}`),
		frame(`{"jsonrpc":"2.0","id":2,"method":"textDocument/completion","params":{"textDocument":{"uri":"cd.icg"},"position":{"line":0,"character":29}}}`),
		frame(`{"jsonrpc":"2.0","id":3,"method":"completionItem/resolve","params":{"label":"sqrt","data":{"label":"sqrt"}}}`),
		frame(`{"jsonrpc":"2.0","id":4,"method":"shutdown"}`),
	)
	if !strings.Contains(out, "Square root") {
		t.Errorf("resolved completion did not include documentation:\n%s", out)
	}
}

func TestDefinition(t *testing.T) {
	out := runServer(t,
		frame(`{"jsonrpc":"2.0","id":1,"method":"initialize","params":{}}`),
		frame(`{"jsonrpc":"2.0","method":"textDocument/didOpen","params":{"textDocument":{"uri":"d.icg","text":"func foo() {}\nfunc main() { foo() }"}}}`),
		frame(`{"jsonrpc":"2.0","id":2,"method":"textDocument/definition","params":{"textDocument":{"uri":"d.icg"},"position":{"line":1,"character":15}}}`),
		frame(`{"jsonrpc":"2.0","id":3,"method":"shutdown"}`),
	)
	if !strings.Contains(out, `"line":0`) {
		t.Errorf("definition did not point at the declaration:\n%s", out)
	}
}

func TestCleanDocumentHasNoDiagnostics(t *testing.T) {
	out := runServer(t,
		frame(`{"jsonrpc":"2.0","id":1,"method":"initialize","params":{}}`),
		frame(`{"jsonrpc":"2.0","method":"textDocument/didOpen","params":{"textDocument":{"uri":"ok.icg","text":"func main() { d0.On = 1 }"}}}`),
		frame(`{"jsonrpc":"2.0","id":2,"method":"shutdown"}`),
	)
	if strings.Contains(out, "undefined variable") {
		t.Errorf("unexpected diagnostic:\n%s", out)
	}
}

func TestTickLoopListMessage(t *testing.T) {
	// `yield / l / s / j` is one loop of four instructions per iteration that
	// spans ticks (the yield). The summary must carry the count, not the bare
	// "最快..最慢" placeholder it used to print.
	code := "yield\nl r0 d1:0 Channel0\ns d0 On r0\nj 0\n"
	diags := tickLoopList([]tickUnit{{code: code, lineMap: identityLineMap(code)}}, "c.icg", true)
	if len(diags) != 1 {
		t.Fatalf("got %d diagnostics, want 1", len(diags))
	}
	msg := diags[0].Message
	if !strings.Contains(msg, "共 1 个循环（每圈 4 条）") {
		t.Errorf("summary is missing the per-iteration count:\n%s", msg)
	}
	if strings.Contains(msg, "最快") || strings.Contains(msg, "最慢") {
		t.Errorf("summary still contains the empty placeholder:\n%s", msg)
	}
}

func TestCompletionContext(t *testing.T) {
	cases := []struct {
		name    string
		text    string
		pos     string
		want    string
		notWant string
	}{
		{"device logic type", "d0.", `{"line":0,"character":3}`, "Temperature", `"label":"func"`},
		{"battery output power", "d2.", `{"line":0,"character":3}`, "PowerActual", `"label":"func"`},
		{"battery input power", "d2.", `{"line":0,"character":3}`, "PowerPotential", `"label":"func"`},
		{"generator power", "d1.", `{"line":0,"character":3}`, "PowerGeneration", `"label":"func"`},
		{"batch method", "batch.", `{"line":0,"character":6}`, "readName", "Temperature"},
		{"sorter method", "sorter.", `{"line":0,"character":7}`, "filterSortingClass", "Temperature"},
		{"printer method", "printer.", `{"line":0,"character":8}`, "executeRecipe", "Temperature"},
		{"read by id builtin", "readBy", `{"line":0,"character":6}`, "readById", ""},
		{"write by id builtin", "writeBy", `{"line":0,"character":7}`, "writeById", ""},
		{"bare enum member", "Equals", `{"line":0,"character":6}`, "Equals", ""},
		{"raw constant", "deg2rad", `{"line":0,"character":7}`, "deg2rad", ""},
		{"special builtin hash", "has", `{"line":0,"character":3}`, `"label":"hash"`, ""},
		{"batch mode name", "Sum", `{"line":0,"character":3}`, "Sum", ""},
		{"special register", "ra", `{"line":0,"character":2}`, `"label":"ra"`, ""},
		{"stack size enum", "SorterStack.", `{"line":0,"character":12}`, "Size", `"label":"func"`},
		{"condition operation enum", "ConditionOperation.", `{"line":0,"character":19}`, "Equals", `"label":"func"`},
		{"enum member", "SorterInstruction.", `{"line":0,"character":18}`, "FilterPrefabHashEquals", `"label":"func"`},
		{"logic type member", "LogicType.", `{"line":0,"character":10}`, "Temperature", `"label":"func"`},
		{"display mode member", "DisplayMode.", `{"line":0,"character":12}`, "Percent", `"label":"func"`},
		{"sound member", "Sound.", `{"line":0,"character":6}`, "Alarm1", `"label":"func"`},
		{"power mode member", "PowerMode.", `{"line":0,"character":10}`, "Charging", `"label":"func"`},
		{"color member", "Color.", `{"line":0,"character":6}`, "Purple", `"label":"func"`},
		{"slot type", "d0.slot[0].", `{"line":0,"character":11}`, "Occupied", `"label":"func"`},
		{"channel accessor on a port", "d0.", `{"line":0,"character":3}`, `"label":"channel"`, ""},
		{"slot accessor on an aliased device", "dMem.", `{"line":0,"character":5}`, `"label":"slot"`, ""},
		{"batch arg device logic", "batch.write(d0.", `{"line":0,"character":15}`, "Temperature", "StructureBattery"},
		{"batch arg hash string", `batch.write(hash("Iro`, `{"line":0,"character":20}`, "ItemIronOre", ""},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			out := runServer(t,
				frame(`{"jsonrpc":"2.0","id":1,"method":"initialize","params":{}}`),
				frame(`{"jsonrpc":"2.0","method":"textDocument/didOpen","params":{"textDocument":{"uri":"c.icg","text":`+jsonString(c.text)+`}}}`),
				frame(`{"jsonrpc":"2.0","id":2,"method":"textDocument/completion","params":{"textDocument":{"uri":"c.icg"},"position":`+c.pos+`}}`),
				frame(`{"jsonrpc":"2.0","id":3,"method":"shutdown"}`),
			)
			if !strings.Contains(out, c.want) {
				t.Errorf("completion missing %q:\n%s", c.want, out)
			}
			if c.notWant != "" && strings.Contains(out, c.notWant) {
				t.Errorf("completion unexpectedly contains %q:\n%s", c.notWant, out)
			}
		})
	}
}

func TestCompletionArgPosition(t *testing.T) {
	cases := []struct {
		name    string
		uri     string
		text    string
		want    string
		newText string
	}{
		{"batch typeHash", "a.icg", "batch.write(Str", "StructureBattery", `"newText":"hash(\"StructureBattery\")"`},
		{"batch write logic", "b.icg", `batch.write(hash("StructureBattery"), `, "Temperature", `"newText":"\"Temperature\""`},
		{"batch read logic", "c.icg", `batch.read(hash("StructureBattery"), `, "Temperature", `"newText":"\"Temperature\""`},
		{"batch read mode", "d.icg", `batch.read(hash("StructureBattery"), "Temperature", `, "Average", `"newText":"\"Average\""`},
		{"batch writeName logic", "n.icg", `batch.writeName(hash("StructureBattery"), hash("Bank 1"), `, "Temperature", `"newText":"\"Temperature\""`},
		{"batch logic in string", "e.icg", `batch.write(hash("StructureBattery"), "Tem`, "Temperature", `"newText":"Temperature"`},
		{"sorter prefab", "f.icg", "sorter.filterPrefabHash(", "ItemIronOre", `"newText":"hash(\"ItemIronOre\")"`},
		{"printer prefab", "g.icg", "printer.executeRecipe(50, ", "ItemIronOre", `"newText":"hash(\"ItemIronOre\")"`},
		{"readReagent hash", "h.icg", "readReagent(d0, 0, ", "ItemIronOre", `"newText":"hash(\"ItemIronOre\")"`},
		{"readById logic", "i.icg", "readById(1, ", "Temperature", `"newText":"\"Temperature\""`},
		{"native sbn type", "j.ic", "sbn ", "StructureBattery", `"newText":"HASH(\"StructureBattery\")"`},
		{"native lb type", "k.ic", "lb r0 ", "StructureBattery", `"newText":"HASH(\"StructureBattery\")"`},
		{"native lb logic", "l.ic", `lb r0 HASH("StructureBattery") `, "Temperature", `"newText":"Temperature"`},
		{"native lb mode", "m.ic", `lb r0 HASH("StructureBattery") Temperature `, "Average", `"newText":"Average"`},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			pos := fmt.Sprintf(`{"line":0,"character":%d}`, len(c.text))
			out := openAndRequest(t, c.uri, c.text, "textDocument/completion", `,"position":`+pos)
			if !strings.Contains(out, c.want) {
				t.Errorf("completion missing %q:\n%s", c.want, out)
			}
			if c.newText != "" && !strings.Contains(out, c.newText) {
				t.Errorf("completion missing textEdit %q:\n%s", c.newText, out)
			}
		})
	}
}

func TestCompletionUserSymbols(t *testing.T) {
	out := runServer(t,
		frame(`{"jsonrpc":"2.0","id":1,"method":"initialize","params":{}}`),
		frame(`{"jsonrpc":"2.0","method":"textDocument/didOpen","params":{"textDocument":{"uri":"u.icg","text":"func helper() {}\nconst MaxTemp = 1\nhelper"}}}`),
		frame(`{"jsonrpc":"2.0","id":2,"method":"textDocument/completion","params":{"textDocument":{"uri":"u.icg"},"position":{"line":2,"character":6}}}`),
		frame(`{"jsonrpc":"2.0","id":3,"method":"shutdown"}`),
	)
	for _, want := range []string{"helper", "MaxTemp"} {
		if !strings.Contains(out, want) {
			t.Errorf("completion missing user symbol %q:\n%s", want, out)
		}
	}
}

func TestIncrementalChange(t *testing.T) {
	out := runServer(t,
		frame(`{"jsonrpc":"2.0","id":1,"method":"initialize","params":{}}`),
		frame(`{"jsonrpc":"2.0","method":"textDocument/didOpen","params":{"textDocument":{"uri":"i.icg","text":"func main() { d0.On = 1 }"}}}`),
		frame(`{"jsonrpc":"2.0","method":"textDocument/didChange","params":{"textDocument":{"uri":"i.icg"},"contentChanges":[{"range":{"start":{"line":0,"character":22},"end":{"line":0,"character":23}},"text":"bar"}]}}`),
		frame(`{"jsonrpc":"2.0","id":2,"method":"shutdown"}`),
	)
	if !strings.Contains(out, "undefined variable") {
		t.Errorf("incremental edit not applied:\n%s", out)
	}
}

func jsonString(s string) string {
	b, _ := jsonMarshal(s)
	return string(b)
}

func jsonMarshal(v any) ([]byte, error) {
	return json.Marshal(v)
}

func openAndRequest(t *testing.T, uri, text, method, extra string) string {
	t.Helper()
	return runServer(t,
		frame(`{"jsonrpc":"2.0","id":1,"method":"initialize","params":{}}`),
		frame(`{"jsonrpc":"2.0","method":"textDocument/didOpen","params":{"textDocument":{"uri":"`+uri+`","text":`+jsonString(text)+`}}}`),
		frame(`{"jsonrpc":"2.0","id":2,"method":"`+method+`","params":{"textDocument":{"uri":"`+uri+`"}`+extra+`}}`),
		frame(`{"jsonrpc":"2.0","id":3,"method":"shutdown"}`),
	)
}

func TestDocumentSymbol(t *testing.T) {
	out := openAndRequest(t, "s.icg", "func main() {\n    x := 1\n}\nconst A = 2", "textDocument/documentSymbol", "")
	for _, want := range []string{`"name":"main"`, `"name":"x"`, `"name":"A"`} {
		if !strings.Contains(out, want) {
			t.Errorf("documentSymbol missing %s:\n%s", want, out)
		}
	}
}

func TestFoldingRange(t *testing.T) {
	out := openAndRequest(t, "f.icg", "func main() {\n    x := 1\n    y := 2\n}", "textDocument/foldingRange", "")
	if !strings.Contains(out, `"startLine":0`) || !strings.Contains(out, `"endLine":3`) {
		t.Errorf("foldingRange missing function body:\n%s", out)
	}
}

func TestReferencesAndRename(t *testing.T) {
	text := "func main() {\n    x := 1\n    y := x\n}"
	pos := `"position":{"line":1,"character":4}`
	refs := openAndRequest(t, "r.icg", text, "textDocument/references", ","+pos)
	if strings.Count(refs, `"range"`) < 2 {
		t.Errorf("references should find both x uses:\n%s", refs)
	}
	ren := openAndRequest(t, "r.icg", text, "textDocument/rename", ","+pos+`,"newName":"total"`)
	if !strings.Contains(ren, `"newText":"total"`) {
		t.Errorf("rename did not produce edits:\n%s", ren)
	}
}

func TestSignatureHelp(t *testing.T) {
	text := "func add(a num, b num) num { return a + b }\nfunc main() { add( }"
	out := openAndRequest(t, "sig.icg", text, "textDocument/signatureHelp", `,"position":{"line":1,"character":18}`)
	if !strings.Contains(out, "add(a num, b num)") {
		t.Errorf("signature help missing function signature:\n%s", out)
	}
	if !strings.Contains(out, `"parameters":[`) || !strings.Contains(out, `"label":[4,9]`) || !strings.Contains(out, `"label":[11,16]`) {
		t.Errorf("signature help missing or mis-ranged parameters:\n%s", out)
	}
}

func TestSignatureHelpQualifiedMethods(t *testing.T) {
	cases := []struct {
		name       string
		text       string
		wantLabel  string
		activeWant string
	}{
		{"batch", `func main() { batch.write(hash("StructureBattery"), "On", `, "batch.write(typeHash, logic, value)", `"activeParameter":2`},
		{"sorter", `func main() { sorter.filterSortingClass(`, "sorter.filterSortingClass(op, class)", `"activeParameter":0`},
		{"printer", `func main() { printer.executeRecipe(50, `, "printer.executeRecipe(quantity, prefabHash)", `"activeParameter":1`},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			pos := fmt.Sprintf(`,"position":{"line":0,"character":%d}`, len(tc.text))
			out := openAndRequest(t, tc.name+".icg", tc.text, "textDocument/signatureHelp", pos)
			if !strings.Contains(out, tc.wantLabel) {
				t.Errorf("signature help missing %q:\n%s", tc.wantLabel, out)
			}
			if !strings.Contains(out, `"parameters":[`) || !strings.Contains(out, tc.activeWant) {
				t.Errorf("signature help missing parameter info / active parameter:\n%s", out)
			}
		})
	}
}

func TestCodeActionDidYouMean(t *testing.T) {
	diag := `"context":{"diagnostics":[{"range":{"start":{"line":0,"character":3},"end":{"line":0,"character":13}},"message":"unknown logic type \"Temperatur\"; did you mean \"Temperature\"?","severity":2,"source":"ic10c"}]}`
	out := openAndRequest(t, "ca.icg", "d0.Temperatur", "textDocument/codeAction", ","+diag)
	if !strings.Contains(out, `"newText":"Temperature"`) {
		t.Errorf("code action did not replace the whole typo with Temperature:\n%s", out)
	}
	if !strings.Contains(out, `"title":"Change logic type to Temperature"`) {
		t.Errorf("code action title missing:\n%s", out)
	}
}

func TestCodeActionUnknownEnum(t *testing.T) {
	diag := `"context":{"diagnostics":[{"range":{"start":{"line":0,"character":6},"end":{"line":0,"character":10}},"message":"unknown enum \"Color.Blck\"; did you mean \"Color.Black\"? (emitting verbatim)","severity":2,"source":"ic10c"}]}`
	out := openAndRequest(t, "ce.icg", "Color.Blck", "textDocument/codeAction", ","+diag)
	if !strings.Contains(out, `"title":"Change enum member to Color.Black"`) {
		t.Errorf("code action did not suggest the right enum member:\n%s", out)
	}
	if !strings.Contains(out, `"newText":"Black"`) {
		t.Errorf("code action should replace only the member:\n%s", out)
	}
}

func TestSemanticTokens(t *testing.T) {
	out := openAndRequest(t, "st.icg", "func main() { d0.On = 1 }", "textDocument/semanticTokens/full", "")
	if !strings.Contains(out, `"data":[`) || strings.Contains(out, `"data":[]`) {
		t.Errorf("semantic tokens should be non-empty:\n%s", out)
	}
}

// TestSemanticTokensForNewFeatures checks the namespaces/builtins/enums added
// for device-stack programming are classified distinctly.
func TestSemanticTokensForNewFeatures(t *testing.T) {
	src := "func main() { put(d0, 0, sorter.filterSortingClass(Equals, SortingClass.Ores)); " +
		"put(d1, 0, printer.executeRecipe(1, 2)); x := readById(1, LogicType.On); " +
		"y := SorterInstruction.FilterPrefabHashEquals; z := pi; w := Sum }"
	got := map[string]string{}
	for _, tk := range semanticTokensFor(src) {
		if tk.char+tk.length <= len(src) {
			got[src[tk.char:tk.char+tk.length]] = semanticTokenTypes[tk.typ]
		}
	}
	want := map[string]string{
		"sorter":                 "namespace",
		"printer":                "namespace",
		"filterSortingClass":     "property",
		"executeRecipe":          "property",
		"readById":               "builtin",
		"Equals":                 "enumMember", // bare CONDOP name
		"pi":                     "number",     // raw game constant
		"Sum":                    "enumMember", // bare batch mode name
		"SorterInstruction":      "enum",
		"FilterPrefabHashEquals": "enumMember",
		"LogicType":              "enum",
		"On":                     "logicType", // logic types win over enumMember
	}
	for tok, typ := range want {
		if got[tok] != typ {
			t.Errorf("token %q type = %q, want %q", tok, got[tok], typ)
		}
	}
}

func TestInlayHintBudget(t *testing.T) {
	out := openAndRequest(t, "ih.icg", "func main() { d0.On = 1 }", "textDocument/inlayHint", "")
	if !strings.Contains(out, "IC10:") {
		t.Errorf("inlay hint should show the budget:\n%s", out)
	}
	if !strings.Contains(out, "lines") || strings.Contains(out, " 行") {
		t.Errorf("English inlay hint budget should be localized in English:\n%s", out)
	}
}

func TestInlayHintDataAndChineseBudget(t *testing.T) {
	src := "data T = [1, 2]\nfunc main() { x := 1\n d0.Setting = x + T[0] }"
	out := runServer(t,
		frame(`{"jsonrpc":"2.0","id":1,"method":"initialize","params":{"locale":"zh-CN"}}`),
		frame(`{"jsonrpc":"2.0","method":"textDocument/didOpen","params":{"textDocument":{"uri":"ihzh.icg","text":`+jsonString(src)+`}}}`),
		frame(`{"jsonrpc":"2.0","id":2,"method":"textDocument/inlayHint","params":{"textDocument":{"uri":"ihzh.icg"}}}`),
		frame(`{"jsonrpc":"2.0","id":3,"method":"shutdown"}`),
	)
	if !strings.Contains(out, `": data"`) {
		t.Errorf("inlay hint should annotate data tables with : data:\n%s", out)
	}
	if !strings.Contains(out, " 行") || !strings.Contains(out, "字节") || !strings.Contains(out, "寄存器") {
		t.Errorf("Chinese inlay hint budget should be localized in Chinese:\n%s", out)
	}
}

func TestFullTextChange(t *testing.T) {
	out := runServer(t,
		frame(`{"jsonrpc":"2.0","id":1,"method":"initialize","params":{}}`),
		frame(`{"jsonrpc":"2.0","method":"textDocument/didOpen","params":{"textDocument":{"uri":"ft.icg","text":"func main() { d0.On = 1 }"}}}`),
		frame(`{"jsonrpc":"2.0","method":"textDocument/didChange","params":{"textDocument":{"uri":"ft.icg"},"contentChanges":[{"text":"func main() { x := foo }"}]}}`),
		frame(`{"jsonrpc":"2.0","id":2,"method":"shutdown"}`),
	)
	if !strings.Contains(out, "undefined variable") {
		t.Errorf("full-text change not applied:\n%s", out)
	}
}

func TestHoverUnknownHasResult(t *testing.T) {
	out := runServer(t,
		frame(`{"jsonrpc":"2.0","id":1,"method":"initialize","params":{}}`),
		frame(`{"jsonrpc":"2.0","method":"textDocument/didOpen","params":{"textDocument":{"uri":"u.icg","text":"func main() { x := 1 }"}}}`),
		frame(`{"jsonrpc":"2.0","id":2,"method":"textDocument/hover","params":{"textDocument":{"uri":"u.icg"},"position":{"line":0,"character":15}}}`),
		frame(`{"jsonrpc":"2.0","id":3,"method":"shutdown"}`),
	)
	if !strings.Contains(out, `"result":null`) {
		t.Errorf("hover response must include a result field (even null):\n%s", out)
	}
}

func TestStatsNotification(t *testing.T) {
	out := runServer(t,
		frame(`{"jsonrpc":"2.0","id":1,"method":"initialize","params":{}}`),
		frame(`{"jsonrpc":"2.0","method":"textDocument/didOpen","params":{"textDocument":{"uri":"s.icg","text":"func main() { d0.On = 1 }"}}}`),
		frame(`{"jsonrpc":"2.0","id":2,"method":"shutdown"}`),
	)
	if !strings.Contains(out, `"icg/stats"`) || !strings.Contains(out, `"maxLineLen"`) {
		t.Errorf("expected an icg/stats notification with the budget:\n%s", out)
	}
}

func TestStatsNotificationStackDepth(t *testing.T) {
	out := runServer(t,
		frame(`{"jsonrpc":"2.0","id":1,"method":"initialize","params":{}}`),
		// A shared stack keeps the explicit push/pop in the report.
		frame(`{"jsonrpc":"2.0","method":"textDocument/didOpen","params":{"textDocument":{"uri":"sd.icg","text":"// icg: shared-stack\nfunc main() { for { yield()\n push(1); pop() } }"}}}`),
		frame(`{"jsonrpc":"2.0","id":2,"method":"shutdown"}`),
	)
	if !strings.Contains(out, `"stackUser":1`) || !strings.Contains(out, `"stackPush":1`) {
		t.Errorf("expected user stack usage in the icg/stats notification:\n%s", out)
	}
}

func TestStatsNotificationManualStackSlot(t *testing.T) {
	out := runServer(t,
		frame(`{"jsonrpc":"2.0","id":1,"method":"initialize","params":{}}`),
		frame(`{"jsonrpc":"2.0","method":"textDocument/didOpen","params":{"textDocument":{"uri":"sm.icg","text":"func main() { db.stack[9] = 1\nd0.Setting = db.stack[9] }"}}}`),
		frame(`{"jsonrpc":"2.0","id":2,"method":"shutdown"}`),
	)
	if !strings.Contains(out, `"stackUser":1`) || !strings.Contains(out, `"stackManual":10`) {
		t.Errorf("expected manual stack slot usage in the icg/stats notification:\n%s", out)
	}
}

func TestPrefabTable(t *testing.T) {
	out := runServer(t,
		frame(`{"jsonrpc":"2.0","id":1,"method":"initialize","params":{}}`),
		frame(`{"jsonrpc":"2.0","id":2,"method":"ic10/prefabs"}`),
		frame(`{"jsonrpc":"2.0","id":3,"method":"shutdown"}`),
	)
	if !strings.Contains(out, `"prefabs"`) || !strings.Contains(out, `"ItemIronOre"`) {
		t.Errorf("ic10/prefabs should map hashes to prefab names:\n%s", out)
	}
}

func TestHoverDeviceAlias(t *testing.T) {
	out := runServer(t,
		frame(`{"jsonrpc":"2.0","id":1,"method":"initialize","params":{}}`),
		frame(`{"jsonrpc":"2.0","method":"textDocument/didOpen","params":{"textDocument":{"uri":"da.icg","text":"const sensor = d0\nfunc main() { d1.Setting = sensor.Temperature }"}}}`),
		frame(`{"jsonrpc":"2.0","id":2,"method":"textDocument/hover","params":{"textDocument":{"uri":"da.icg"},"position":{"line":1,"character":29}}}`),
		frame(`{"jsonrpc":"2.0","id":3,"method":"shutdown"}`),
	)
	if !strings.Contains(out, "device alias") {
		t.Errorf("hover should describe the device alias:\n%s", out)
	}
}

func TestCompletionPrefabHashArg(t *testing.T) {
	out := runServer(t,
		frame(`{"jsonrpc":"2.0","id":1,"method":"initialize","params":{}}`),
		frame(`{"jsonrpc":"2.0","method":"textDocument/didOpen","params":{"textDocument":{"uri":"p.icg","text":"hash(\"Iron\")"}}}`),
		frame(`{"jsonrpc":"2.0","id":2,"method":"textDocument/completion","params":{"textDocument":{"uri":"p.icg"},"position":{"line":0,"character":10}}}`),
		frame(`{"jsonrpc":"2.0","id":3,"method":"shutdown"}`),
	)
	if !strings.Contains(out, "ItemIronOre") {
		t.Errorf("hash(\"...\") completion missing prefabs:\n%s", out)
	}
	if !strings.Contains(out, `"textEdit"`) {
		t.Errorf("prefab completion should use a textEdit:\n%s", out)
	}
}

func TestHoverPrefabName(t *testing.T) {
	out := runServer(t,
		frame(`{"jsonrpc":"2.0","id":1,"method":"initialize","params":{}}`),
		frame(`{"jsonrpc":"2.0","method":"textDocument/didOpen","params":{"textDocument":{"uri":"pn.icg","text":"hash(\"ItemIronOre\")"}}}`),
		frame(`{"jsonrpc":"2.0","id":2,"method":"textDocument/hover","params":{"textDocument":{"uri":"pn.icg"},"position":{"line":0,"character":9}}}`),
		frame(`{"jsonrpc":"2.0","id":3,"method":"shutdown"}`),
	)
	if !strings.Contains(out, "ItemIronOre") || !strings.Contains(out, "1758427767") {
		t.Errorf("hover did not describe the prefab:\n%s", out)
	}
}

func TestHoverPrefabHash(t *testing.T) {
	out := runServer(t,
		frame(`{"jsonrpc":"2.0","id":1,"method":"initialize","params":{}}`),
		frame(`{"jsonrpc":"2.0","method":"textDocument/didOpen","params":{"textDocument":{"uri":"ph.icg","text":"func main() { d0.Setting = 1758427767 }"}}}`),
		frame(`{"jsonrpc":"2.0","id":2,"method":"textDocument/hover","params":{"textDocument":{"uri":"ph.icg"},"position":{"line":0,"character":30}}}`),
		frame(`{"jsonrpc":"2.0","id":3,"method":"shutdown"}`),
	)
	if !strings.Contains(out, "ItemIronOre") {
		t.Errorf("hover on a prefab hash did not resolve the name:\n%s", out)
	}
}

func TestIC10Completion(t *testing.T) {
	out := openAndRequest(t, "t.ic", "add r0 1 2\n", "textDocument/completion",
		`,"position":{"line":0,"character":2}`)
	if !strings.Contains(out, `"label":"abs"`) || !strings.Contains(out, `"label":"HASH"`) {
		t.Errorf("native IC10 completion missing instructions:\n%s", out)
	}
}

func TestIC10Hover(t *testing.T) {
	out := openAndRequest(t, "t.ic", "abs r0 -5\n", "textDocument/hover",
		`,"position":{"line":0,"character":1}`)
	if !strings.Contains(out, "absolute value") {
		t.Errorf("native IC10 hover missing instruction description:\n%s", out)
	}
}

func TestIC10UnknownInstruction(t *testing.T) {
	out := openAndRequest(t, "t.ic", "foobar r0 1\n", "textDocument/hover",
		`,"position":{"line":0,"character":1}`)
	if !strings.Contains(out, "unknown IC10 instruction") {
		t.Errorf("native IC10 diagnostics missing unknown-instruction error:\n%s", out)
	}
}

func TestIC10PrefabInHash(t *testing.T) {
	out := openAndRequest(t, "t.ic", `HASH("Iron")`, "textDocument/completion",
		`,"position":{"line":0,"character":10}`)
	if !strings.Contains(out, "ItemIronOre") {
		t.Errorf("native IC10 HASH(\"...\") completion missing prefabs:\n%s", out)
	}
}

func TestDocumentLinkPrefab(t *testing.T) {
	out := openAndRequest(t, "d.icg", `func main() { d0.Setting = hash("ItemIronOre") }`, "textDocument/documentLink", "")
	if !strings.Contains(out, "stationeers-wiki.com") || !strings.Contains(out, "search=") {
		t.Errorf("hash(\"...\") should link to the wiki:\n%s", out)
	}
	out = openAndRequest(t, "d2.icg", "func main() { d0.Setting = 1758427767 }", "textDocument/documentLink", "")
	if !strings.Contains(out, "stationeers-wiki.com") {
		t.Errorf("a numeric prefab hash should link to the wiki:\n%s", out)
	}
}

func TestDocumentLinkSkipsModPrefabs(t *testing.T) {
	const name = "ModularDeviceConsole"
	if !builtin.IsModPrefab(name) {
		t.Fatalf("%s should be listed as a mod prefab", name)
	}
	out := openAndRequest(t, "m.icg", `func main() { d0.Setting = hash("`+name+`") }`, "textDocument/documentLink", "")
	if strings.Contains(out, "stationeers-wiki.com") {
		t.Errorf("a mod prefab has no wiki page, so it must not link there:\n%s", out)
	}
	out = openAndRequest(t, "m2.icg", fmt.Sprintf("func main() { d0.Setting = %d }", builtin.Hash(name)), "textDocument/documentLink", "")
	if strings.Contains(out, "stationeers-wiki.com") {
		t.Errorf("a numeric mod prefab hash must not link to the wiki either:\n%s", out)
	}
}

func TestModPackCompletesAndSkipsWiki(t *testing.T) {
	dir := t.TempDir()
	prefabs := `{"formatVersion":1,"gameVersion":"0.2.6437.27829","prefabs":[` +
		`{"name":"Text_K","hash":1448182275,"displayName":"Letter K"}]}`
	if err := os.WriteFile(filepath.Join(dir, "prefabs.json"), []byte(prefabs), 0o644); err != nil {
		t.Fatal(err)
	}
	spec := "LettersMod=" + dir
	init := `{"jsonrpc":"2.0","id":1,"method":"initialize","params":{"initializationOptions":{"modPacks":[` + jsonString(spec) + `]}}}`

	// Completion inside HASH("…") sees the pack's prefab.
	src := `func main() { d0.Setting = hash("Tex") }`
	pos := 36 // just after "Tex"
	out := runServer(t,
		frame(init),
		frame(`{"jsonrpc":"2.0","method":"initialized","params":{}}`),
		frame(`{"jsonrpc":"2.0","method":"textDocument/didOpen","params":{"textDocument":{"uri":"mp.icg","text":`+jsonString(src)+`}}}`),
		frame(fmt.Sprintf(`{"jsonrpc":"2.0","id":2,"method":"textDocument/completion","params":{"textDocument":{"uri":"mp.icg"},"position":{"line":0,"character":%d}}}`, pos)),
		frame(`{"jsonrpc":"2.0","id":3,"method":"shutdown"}`),
	)
	if !strings.Contains(out, "+1 mod prefabs") {
		t.Errorf("the server should report what the pack added:\n%s", out)
	}
	if !strings.Contains(out, "Text_K") {
		t.Errorf("mod pack prefab missing from completion:\n%s", out)
	}
	if !strings.Contains(out, "LettersMod") {
		t.Errorf("completion detail should name the pack:\n%s", out)
	}

	// Hover names the pack; the document link stays away from the wiki.
	src = `func main() { d0.Setting = hash("Text_K") }`
	out = runServer(t,
		frame(init),
		frame(`{"jsonrpc":"2.0","method":"textDocument/didOpen","params":{"textDocument":{"uri":"mp2.icg","text":`+jsonString(src)+`}}}`),
		frame(`{"jsonrpc":"2.0","id":2,"method":"textDocument/hover","params":{"textDocument":{"uri":"mp2.icg"},"position":{"line":0,"character":34}}}`),
		frame(`{"jsonrpc":"2.0","id":3,"method":"textDocument/documentLink","params":{"textDocument":{"uri":"mp2.icg"}}}`),
		frame(`{"jsonrpc":"2.0","id":4,"method":"shutdown"}`),
	)
	if !strings.Contains(out, "LettersMod") {
		t.Errorf("hover should name the mod pack:\n%s", out)
	}
	if strings.Contains(out, "stationeers-wiki.com") {
		t.Errorf("a mod prefab must not link to the community wiki:\n%s", out)
	}
}

func TestIC10Formatting(t *testing.T) {
	out := openAndRequest(t, "f.ic", "move   r0   1\nadd r1 2 3\n", "textDocument/formatting", "")
	if !strings.Contains(out, `"newText"`) || !strings.Contains(out, "move r0 1") {
		t.Errorf("native IC10 formatting failed:\n%s", out)
	}
}

func TestHoverBatteryPower(t *testing.T) {
	src := "func main() { d2.Setting = d2.PowerActual + d2.PowerPotential }"
	out := runServer(t,
		frame(`{"jsonrpc":"2.0","id":1,"method":"initialize","params":{}}`),
		frame(`{"jsonrpc":"2.0","method":"textDocument/didOpen","params":{"textDocument":{"uri":"bp.icg","text":`+jsonString(src)+`}}}`),
		frame(`{"jsonrpc":"2.0","id":2,"method":"textDocument/hover","params":{"textDocument":{"uri":"bp.icg"},"position":{"line":0,"character":34}}}`),
		frame(`{"jsonrpc":"2.0","id":3,"method":"shutdown"}`),
	)
	if !strings.Contains(out, "PowerActual") {
		t.Errorf("hover did not describe PowerActual:\n%s", out)
	}
}

func TestCompletionChipScope(t *testing.T) {
	src := "const Shared = 1\n" +
		"chip a {\n    const LocalA = 2\n    func main() { x := 0 }\n}\n" +
		"chip b {\n    const LocalB = 3\n    func main() { }\n}\n"
	srv := New()
	labels := func(pos lspPosition) string {
		var out []string
		for _, it := range srv.completionItemsFor(src, pos) {
			out = append(out, it.Label)
		}
		return strings.Join(out, ",")
	}
	// Inside chip a: sees Shared and LocalA, not LocalB.
	a := labels(lspPosition{Line: 3, Character: 20})
	if !strings.Contains(a, "LocalA") || !strings.Contains(a, "Shared") {
		t.Errorf("chip a completion missing Shared/LocalA:\n%s", a)
	}
	if strings.Contains(a, "LocalB") {
		t.Errorf("chip a completion should not offer LocalB:\n%s", a)
	}
	// Inside chip b: sees LocalB, not LocalA.
	b := labels(lspPosition{Line: 6, Character: 20})
	if !strings.Contains(b, "LocalB") {
		t.Errorf("chip b completion missing LocalB:\n%s", b)
	}
	if strings.Contains(b, "LocalA") {
		t.Errorf("chip b completion should not offer LocalA:\n%s", b)
	}
}

func TestBusEditorSupport(t *testing.T) {
	// Bus.slot completion.
	src := "bus B {\n    x num\n    y num\n}\nchip c {\n    func main() { B. }\n}\n"
	var labels []string
	for _, it := range New().completionItemsFor(src, lspPosition{Line: 5, Character: 20}) {
		labels = append(labels, it.Label)
	}
	joined := strings.Join(labels, ",")
	if !strings.Contains(joined, "x") || !strings.Contains(joined, "y") {
		t.Errorf("Bus. completion missing slots:\n%s", joined)
	}

	// Hover on an inline bus slot access shows its channel.
	hoverSrc := "bus B {\n    x num\n}\nchip c {\n    func main() { B.x[d5][1] = 1 }\n}\n"
	out := openAndRequest(t, "b.icg", hoverSrc, "textDocument/hover", `,"position":{"line":4,"character":20}`)
	if !strings.Contains(out, "Channel0") {
		t.Errorf("hover on a bus slot missing the channel:\n%s", out)
	}
}

// TestImportsResolveInLSP checks the editor follows an import relative to the
// document, so names from an imported file are not reported as undefined.
func TestImportsResolveInLSP(t *testing.T) {
	dir := t.TempDir()
	if err := os.WriteFile(filepath.Join(dir, "lib.icg"),
		[]byte("func helper(x num) num { return x + 1 }\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	text := "import \"lib.icg\"\nfunc main() { d0.Setting = helper(1) }\n"
	mainPath := filepath.Join(dir, "main.icg")
	if err := os.WriteFile(mainPath, []byte(text), 0o644); err != nil {
		t.Fatal(err)
	}
	uri := "file://" + filepath.ToSlash(mainPath)
	out := openAndRequest(t, uri, text, "textDocument/documentSymbol", "")
	if strings.Contains(out, `"severity":1`) {
		t.Errorf("imported symbol should resolve without errors:\n%s", out)
	}
}

// TestImportPathCompletion checks `import "` lists the .icg files next to the
// document.
func TestImportPathCompletion(t *testing.T) {
	dir := t.TempDir()
	if err := os.WriteFile(filepath.Join(dir, "lib.icg"), []byte("const A = 1\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(dir, "other.icg"), []byte("const B = 2\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	mainPath := filepath.Join(dir, "main.icg")
	text := "import \""
	if err := os.WriteFile(mainPath, []byte(text), 0o644); err != nil {
		t.Fatal(err)
	}
	uri := "file://" + filepath.ToSlash(mainPath)
	out := openAndRequest(t, uri, text, "textDocument/completion", `,"position":{"line":0,"character":8}`)
	if !strings.Contains(out, "lib.icg") || !strings.Contains(out, "other.icg") {
		t.Errorf("import completion should list sibling .icg files:\n%s", out)
	}
}

// TestCreateImportCodeAction checks a missing import offers to create the file.
func TestCreateImportCodeAction(t *testing.T) {
	dir := t.TempDir()
	mainPath := filepath.Join(dir, "main.icg")
	text := "import \"nope.icg\"\nfunc main() { d0.On = 1 }\n"
	if err := os.WriteFile(mainPath, []byte(text), 0o644); err != nil {
		t.Fatal(err)
	}
	uri := "file://" + filepath.ToSlash(mainPath)
	diag := `"context":{"diagnostics":[{"range":{"start":{"line":0,"character":8},"end":{"line":0,"character":17}},"message":"cannot find import \"nope.icg\"","severity":1,"source":"ic10c"}]}`
	out := openAndRequest(t, uri, text, "textDocument/codeAction", ","+diag)
	if !strings.Contains(out, `"kind":"create"`) || !strings.Contains(out, "nope.icg") {
		t.Errorf("expected a create-file quickfix:\n%s", out)
	}
	if !strings.Contains(out, `"documentChanges"`) || !strings.Contains(out, `"textDocument"`) || !strings.Contains(out, `"newText"`) {
		t.Errorf("create-file quickfix should create the resource and insert initial text:\n%s", out)
	}
}

// TestAllPrefabCompletionUsesCatalog checks that, once the in-game export has
// been imported, `all(Prefab).` offers that prefab's own properties.
func TestAllPrefabCompletionUsesCatalog(t *testing.T) {
	builtin.DeviceCatalog["StructureTestGadget"] = builtin.Device{
		Name: "StructureTestGadget",
		Properties: []builtin.DeviceProperty{
			{Name: "Pressure", Type: 5, Read: true},
			{Name: "On", Type: 28, Read: true, Write: true},
		},
	}
	defer delete(builtin.DeviceCatalog, "StructureTestGadget")

	text := "func main() { x := all(StructureTestGadget)."
	extra := fmt.Sprintf(`,"position":{"line":0,"character":%d}`, len(text))
	out := openAndRequest(t, "cat.icg", text, "textDocument/completion", extra)
	if !strings.Contains(out, "Pressure") || !strings.Contains(out, "logic type · rw") {
		t.Errorf("expected the catalog's properties:\n%s", out)
	}
	if strings.Contains(out, `"label":"Temperature"`) {
		t.Errorf("should not offer the whole vocabulary:\n%s", out)
	}
}

// writeImportPair writes main.icg plus a sibling lib.icg and returns their URIs.
func writeImportPair(t *testing.T, libSrc, mainSrc string) (dir, libPath, mainPath, uri, libURI string) {
	t.Helper()
	dir = t.TempDir()
	libPath = filepath.Join(dir, "lib.icg")
	if err := os.WriteFile(libPath, []byte(libSrc), 0o644); err != nil {
		t.Fatal(err)
	}
	mainPath = filepath.Join(dir, "main.icg")
	if err := os.WriteFile(mainPath, []byte(mainSrc), 0o644); err != nil {
		t.Fatal(err)
	}
	uri = "file://" + filepath.ToSlash(mainPath)
	libURI = "file://" + filepath.ToSlash(libPath)
	return
}

// TestImportDefinition jumps into an imported file for a symbol it declares.
func TestImportDefinition(t *testing.T) {
	_, _, _, uri, libURI := writeImportPair(t,
		"func helper(x num) num { return x + 1 }\n",
		"import \"lib.icg\"\nfunc main() { d0.Setting = helper(1) }\n")
	pos := `"position":{"line":1,"character":27}`
	out := openAndRequest(t, uri, "import \"lib.icg\"\nfunc main() { d0.Setting = helper(1) }\n", "textDocument/definition", ","+pos)
	if !strings.Contains(out, libURI) {
		t.Errorf("definition should point into %s:\n%s", libURI, out)
	}
}

// TestImportDiagnosticsRouteToFile publishes an imported file's errors against
// that file's own URI, not against the importing document.
func TestImportDiagnosticsRouteToFile(t *testing.T) {
	_, _, _, uri, libURI := writeImportPair(t,
		"func helper() num { return nope }\n",
		"import \"lib.icg\"\nfunc main() { d0.Setting = helper() }\n")
	out := openAndRequest(t, uri, "import \"lib.icg\"\nfunc main() { d0.Setting = helper() }\n", "textDocument/documentSymbol", "")
	if !strings.Contains(out, `"uri":"`+libURI+`"`) {
		t.Errorf("imported diagnostics should be published against %s:\n%s", libURI, out)
	}
}

// TestImportDocumentLink links the import path to the file it resolves to.
func TestImportDocumentLink(t *testing.T) {
	_, _, _, uri, libURI := writeImportPair(t,
		"const A = 1\n",
		"import \"lib.icg\"\nfunc main() { d0.Setting = A }\n")
	out := openAndRequest(t, uri, "import \"lib.icg\"\nfunc main() { d0.Setting = A }\n", "textDocument/documentLink", "")
	if !strings.Contains(out, libURI) {
		t.Errorf("import document link missing %s:\n%s", libURI, out)
	}
}

// TestImportHover describes the path an `import` resolves to.
func TestImportHover(t *testing.T) {
	_, _, _, uri, _ := writeImportPair(t,
		"const A = 1\n",
		"import \"lib.icg\"\nfunc main() { d0.Setting = A }\n")
	pos := `"position":{"line":0,"character":10}`
	out := openAndRequest(t, uri, "import \"lib.icg\"\nfunc main() { d0.Setting = A }\n", "textDocument/hover", ","+pos)
	if !strings.Contains(out, "lib.icg") {
		t.Errorf("import hover should mention the resolved file:\n%s", out)
	}
}

// TestImportLibDirs finds an import in a directory passed through
// initializationOptions.libDirs rather than next to the document.
func TestImportLibDirs(t *testing.T) {
	dir := t.TempDir()
	libDir := filepath.Join(dir, "libs")
	if err := os.MkdirAll(libDir, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(libDir, "shared.icg"),
		[]byte("func helper(x num) num { return x + 1 }\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	text := "import \"shared.icg\"\nfunc main() { d0.Setting = helper(1) }\n"
	mainPath := filepath.Join(dir, "main.icg")
	if err := os.WriteFile(mainPath, []byte(text), 0o644); err != nil {
		t.Fatal(err)
	}
	uri := "file://" + filepath.ToSlash(mainPath)
	out := runServer(t,
		frame(`{"jsonrpc":"2.0","id":1,"method":"initialize","params":{"initializationOptions":{"libDirs":[`+jsonString(libDir)+`]}}}`),
		frame(`{"jsonrpc":"2.0","method":"textDocument/didOpen","params":{"textDocument":{"uri":"`+uri+`","text":`+jsonString(text)+`}}}`),
		frame(`{"jsonrpc":"2.0","id":2,"method":"textDocument/definition","params":{"textDocument":{"uri":"`+uri+`"},"position":{"line":1,"character":27}}}`),
		frame(`{"jsonrpc":"2.0","id":3,"method":"shutdown"}`),
	)
	want := "file://" + filepath.ToSlash(filepath.Join(libDir, "shared.icg"))
	if !strings.Contains(out, want) {
		t.Errorf("libDirs import should resolve to %s:\n%s", want, out)
	}
}

// TestLoaderLinesInStats reports the one-time loader's line count when a program
// needs one.
func TestLoaderLinesInStats(t *testing.T) {
	text := "data T = [1, 2, 3]\nfunc main() { d0.Setting = T[0] }\n"
	out := openAndRequest(t, "loader.icg", text, "textDocument/documentSymbol", "")
	if !strings.Contains(out, `"loaderLines"`) {
		t.Errorf("stats should report loaderLines for a data segment:\n%s", out)
	}
}

// TestImportDiagnosticsCleared removes the import and expects the imported
// file's earlier diagnostics to be cleared.
func TestImportDiagnosticsCleared(t *testing.T) {
	dir := t.TempDir()
	libPath := filepath.Join(dir, "lib.icg")
	if err := os.WriteFile(libPath, []byte("func helper() num { return nope }\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	withImport := "import \"lib.icg\"\nfunc main() { d0.Setting = helper() }\n"
	mainPath := filepath.Join(dir, "main.icg")
	if err := os.WriteFile(mainPath, []byte(withImport), 0o644); err != nil {
		t.Fatal(err)
	}
	uri := "file://" + filepath.ToSlash(mainPath)
	libURI := "file://" + filepath.ToSlash(libPath)
	without := "func main() { d0.On = 1 }\n"
	out := runServer(t,
		frame(`{"jsonrpc":"2.0","id":1,"method":"initialize","params":{}}`),
		frame(`{"jsonrpc":"2.0","method":"textDocument/didOpen","params":{"textDocument":{"uri":"`+uri+`","text":`+jsonString(withImport)+`}}}`),
		frame(`{"jsonrpc":"2.0","method":"textDocument/didChange","params":{"textDocument":{"uri":"`+uri+`"},"contentChanges":[{"text":`+jsonString(without)+`}]}}`),
		frame(`{"jsonrpc":"2.0","id":2,"method":"shutdown"}`),
	)
	if !strings.Contains(out, `"diagnostics":[],"uri":"`+libURI+`"`) {
		t.Errorf("import diagnostics should be cleared after removing the import:\n%s", out)
	}
}

// TestImportDiagnosticsKeepOpenImported does not clear an imported file's
// diagnostics while that file is itself open (it owns them).
func TestImportDiagnosticsKeepOpenImported(t *testing.T) {
	dir := t.TempDir()
	libPath := filepath.Join(dir, "lib.icg")
	libSrc := "func helper() num { return nope }\n"
	if err := os.WriteFile(libPath, []byte(libSrc), 0o644); err != nil {
		t.Fatal(err)
	}
	withImport := "import \"lib.icg\"\nfunc main() { d0.Setting = helper() }\n"
	mainPath := filepath.Join(dir, "main.icg")
	if err := os.WriteFile(mainPath, []byte(withImport), 0o644); err != nil {
		t.Fatal(err)
	}
	uri := "file://" + filepath.ToSlash(mainPath)
	libURI := "file://" + filepath.ToSlash(libPath)
	without := "func main() { d0.On = 1 }\n"
	out := runServer(t,
		frame(`{"jsonrpc":"2.0","id":1,"method":"initialize","params":{}}`),
		frame(`{"jsonrpc":"2.0","method":"textDocument/didOpen","params":{"textDocument":{"uri":"`+libURI+`","text":`+jsonString(libSrc)+`}}}`),
		frame(`{"jsonrpc":"2.0","method":"textDocument/didOpen","params":{"textDocument":{"uri":"`+uri+`","text":`+jsonString(withImport)+`}}}`),
		frame(`{"jsonrpc":"2.0","method":"textDocument/didChange","params":{"textDocument":{"uri":"`+uri+`"},"contentChanges":[{"text":`+jsonString(without)+`}]}}`),
		frame(`{"jsonrpc":"2.0","id":2,"method":"shutdown"}`),
	)
	if strings.Contains(out, `"diagnostics":[],"uri":"`+libURI+`"`) {
		t.Errorf("open imported file diagnostics must not be cleared:\n%s", out)
	}
}

// TestTickAdvisoryDiagnostics: a busy-wait loop and an idle segment are reported
// even when nothing exceeds the budget, because both waste a whole tick.
func TestTickAdvisoryDiagnostics(t *testing.T) {
	// poll: no yield inside the loop, only re-reading a device.
	poll := "yield\nl r0 d0 On\nbeqz r0 1\nj 0\n"
	units := []tickUnit{{code: poll, lineMap: identityLineMap(poll)}}
	diags := tickDiagnostics(units, "file:///t.ic", true)
	codes := map[string]bool{}
	for _, d := range diags {
		codes[d.Code] = true
	}
	if !codes["poll-loop"] {
		t.Errorf("a busy-wait should be reported as poll-loop, got %+v", diags)
	}

	// idle: a yield followed by a jump back to another yield.
	idle := "yield\nd0.On = 1\nyield\nj 0\n"
	diags = tickDiagnostics([]tickUnit{{code: idle, lineMap: identityLineMap(idle)}}, "file:///t.ic", true)
	codes = map[string]bool{}
	for _, d := range diags {
		codes[d.Code] = true
	}
	if !codes["idle-segment"] {
		t.Errorf("two yields in a row should be reported as idle-segment, got %+v", diags)
	}

	// A clean program produces neither.
	clean := "yield\nd0.On = 1\nj 0\n"
	if d := tickDiagnostics([]tickUnit{{code: clean, lineMap: identityLineMap(clean)}}, "file:///t.ic", true); len(d) != 0 {
		t.Errorf("a clean program should produce no advisory, got %+v", d)
	}
}

func TestIC10AliasRebindWarning(t *testing.T) {
	// The second binding only takes effect for lines after it: a branch that
	// jumps over it cannot switch the device at runtime.
	src := "alias dish d0\ns dish On 1\nalias dish d1\ns dish On 0\n"
	out := openAndRequest(t, "ar.ic", src, "textDocument/hover", `,"position":{"line":0,"character":0}`)
	if !strings.Contains(out, "ic10-alias-rebind") {
		t.Fatalf("expected an alias-rebind warning:\n%s", out)
	}
	if !strings.Contains(out, "compile-time") {
		t.Errorf("the warning should say aliases are compile-time:\n%s", out)
	}

	// Re-binding to the same value is not a rebind.
	out = openAndRequest(t, "ar2.ic", "alias dish d0\ns dish On 1\nalias dish d0\ns dish On 0\n",
		"textDocument/hover", `,"position":{"line":0,"character":0}`)
	if strings.Contains(out, "ic10-alias-rebind") {
		t.Errorf("same-value re-alias should not warn:\n%s", out)
	}
}

// TestConfigForwardingAndDidChangeConfiguration checks that compile options
// reach the language server and that didChangeConfiguration re-publishes
// diagnostics with the new options.
func TestConfigForwardingAndDidChangeConfiguration(t *testing.T) {
	src := "func main() { d0.Mode = 1; d0.On = 1; d0.Lock = 1; for { yield(); d1.On = d2.On } }\n"
	out := runServer(t,
		frame(`{"jsonrpc":"2.0","id":1,"method":"initialize","params":{"initializationOptions":{"extractSetup":true}}}`),
		frame(`{"jsonrpc":"2.0","method":"textDocument/didOpen","params":{"textDocument":{"uri":"cfg.icg","text":`+jsonString(src)+`}}}`),
		frame(`{"jsonrpc":"2.0","id":2,"method":"shutdown"}`),
	)
	if !strings.Contains(out, `"loaderLines"`) {
		t.Errorf("initializationOptions.extractSetup should produce a loader in stats:\n%s", out)
	}

	text := "func main() { d0.On = 1; d1.On = 1 }"
	out = runServer(t,
		frame(`{"jsonrpc":"2.0","id":1,"method":"initialize","params":{}}`),
		frame(`{"jsonrpc":"2.0","method":"textDocument/didOpen","params":{"textDocument":{"uri":"lim.icg","text":`+jsonString(text)+`}}}`),
		frame(`{"jsonrpc":"2.0","method":"workspace/didChangeConfiguration","params":{"settings":{"icg":{"maxLines":1}}}}`),
		frame(`{"jsonrpc":"2.0","id":2,"method":"shutdown"}`),
	)
	if !strings.Contains(out, "exceeding the 1 line limit") {
		t.Errorf("didChangeConfiguration maxLines should update diagnostics:\n%s", out)
	}
}

// TestMultiChipStatsLoops checks that multi-chip status/tick loops do not
// duplicate chip 0 (the top-level result mirrors it) and name each chip.
func TestMultiChipStatsLoops(t *testing.T) {
	src := "chip a { func main() { for { yield()\n d0.On = 1 } } }\nchip b { func main() { for { yield()\n d1.On = 1 } } }\n"
	out := runServer(t,
		frame(`{"jsonrpc":"2.0","id":1,"method":"initialize","params":{}}`),
		frame(`{"jsonrpc":"2.0","method":"textDocument/didOpen","params":{"textDocument":{"uri":"multi.icg","text":`+jsonString(src)+`}}}`),
		frame(`{"jsonrpc":"2.0","id":2,"method":"shutdown"}`),
	)
	if n := strings.Count(out, `"spans":`); n != 2 {
		t.Errorf("expected one tick loop per chip (got %d):\n%s", n, out)
	}
	for _, chip := range []string{"a", "b"} {
		if n := strings.Count(out, `"chip":"`+chip+`"`); n != 1 {
			t.Errorf("expected exactly one labelled loop for chip %s (got %d):\n%s", chip, n, out)
		}
	}
}

func TestApplyConfigCompileOptions(t *testing.T) {
	s := New()
	s.applyConfig(json.RawMessage(`{
		"stableIns":true,"autoTable":true,"jumpTable":true,"relJump":true,
		"legacyById":true,"fast":true,"unsafe":true,"dataLayout":"middle",
		"dataAccess":"stack","maxLines":200,"maxBytes":8192,"maxLine":100,
		"dynamicStack":true,"userStack":64,"redundantDeviceWrites":true,
		"mergeRenamedTails":true,"extractSetup":true,"libDirs":["/tmp/libs"]
	}`))
	opts := s.compileOpts()
	if !opts.StableInsOrder || !opts.AutoTable || !opts.JumpTable || !opts.RelJump ||
		!opts.LegacyByID || !opts.Fast || !opts.Unsafe || opts.DataLayout != "middle" ||
		!opts.DataAccessStack || opts.MaxLines != 200 || opts.MaxBytes != 8192 ||
		opts.MaxLineLen != 100 || !opts.DynamicStack || opts.UserStackLimit != 64 ||
		!opts.RedundantDeviceWrites || !opts.MergeRenamedTails || !opts.ExtractSetup {
		t.Fatalf("compileOpts did not apply initialization options: %+v", opts)
	}
	if len(opts.LibDirs) != 1 || opts.LibDirs[0] != "/tmp/libs" {
		t.Fatalf("libDirs = %v", opts.LibDirs)
	}
	// A partial update keeps the other options.
	s.applyConfig(json.RawMessage(`{"icg":{"fast":false}}`))
	opts = s.compileOpts()
	if opts.Fast || !opts.StableInsOrder || opts.MaxLines != 200 {
		t.Fatalf("partial didChangeConfiguration replaced unrelated options: %+v", opts)
	}
}
