package main

import (
	"io"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"ic10go/internal/codegen"
	"ic10go/pkg/ic10"
)

// captureStdout runs fn with os.Stdout redirected to a pipe and returns its
// exit code and captured output.
func captureStdout(t *testing.T, fn func() int) (int, string) {
	t.Helper()
	old := os.Stdout
	r, w, err := os.Pipe()
	if err != nil {
		t.Fatal(err)
	}
	os.Stdout = w
	done := make(chan string)
	go func() {
		b, _ := io.ReadAll(r)
		done <- string(b)
	}()
	rc := fn()
	_ = w.Close()
	os.Stdout = old
	out := <-done
	_ = r.Close()
	return rc, out
}

func TestCmdSizeMultiChip(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "m.icg")
	src := `chip a { func main() { d0.On = 1 } }
chip b {
    func helper(x num) num { return x * 2 }
    func main() { d1.Setting = helper(d2.Setting) }
}
`
	if err := os.WriteFile(path, []byte(src), 0o644); err != nil {
		t.Fatal(err)
	}
	rc, out := captureStdout(t, func() int { return cmdSize([]string{path}) })
	if rc != 0 {
		t.Fatalf("cmdSize rc=%d output:\n%s", rc, out)
	}
	if !strings.Contains(out, "chip a") || !strings.Contains(out, "chip b") {
		t.Errorf("size output missing per-chip sections:\n%s", out)
	}
	if n := strings.Count(out, "lines  "); n != 2 {
		t.Errorf("size output has %d line budgets, want 2:\n%s", n, out)
	}
}

func TestCmdRunMultiChipSetAfterLoader(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "m.icg")
	src := `chip a { func main() { d0.Setting = 1; for { yield() } } }
chip b { func main() { for { yield() } } }
`
	if err := os.WriteFile(path, []byte(src), 0o644); err != nil {
		t.Fatal(err)
	}
	rc, out := captureStdout(t, func() int {
		return cmdRun([]string{"--extract-setup", "--set", "d0.Setting=7", "--steps", "1", path})
	})
	if rc != 0 {
		t.Fatalf("cmdRun rc=%d output:\n%s", rc, out)
	}
	if !strings.Contains(out, "d0.Setting = 7") {
		t.Errorf("--set was overwritten by the loader (wrong initialization order):\n%s", out)
	}
}

func TestParseWireGroup(t *testing.T) {
	g, err := parseWireGroup(" db:0 , d0:1 ")
	if err != nil || len(g) != 2 || g[0] != "db:0" || g[1] != "d0:1" {
		t.Fatalf("parseWireGroup = %v, %v; want [db:0 d0:1]", g, err)
	}
	for _, bad := range []string{"", "db:0", "db:0,db:0", "db:9,d0:0", "db:x,d0:0", "bad,d0:0"} {
		if _, err := parseWireGroup(bad); err == nil {
			t.Errorf("parseWireGroup(%q) succeeded; want error", bad)
		}
	}
}

func TestCmdRunMultiChipWireFlag(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "wire.icg")
	src := `chip a {
    func main() { d1.channel[0][0] = 42; yield(); for { yield() } }
}
chip b {
    func main() { d0.Setting = d2.channel[1][0]; yield(); for { yield() } }
}
`
	if err := os.WriteFile(path, []byte(src), 0o644); err != nil {
		t.Fatal(err)
	}
	rc, out := captureStdout(t, func() int {
		return cmdRun([]string{"--wire", "d1:0,d2:1", "--steps", "5", path})
	})
	if rc != 0 {
		t.Fatalf("cmdRun --wire rc=%d output:\n%s", rc, out)
	}
	if !strings.Contains(out, "d0.Setting = 42") {
		t.Errorf("--wire did not connect d1:0 to d2:1:\n%s", out)
	}
	rc, out = captureStdout(t, func() int {
		return cmdRun([]string{"--steps", "5", path})
	})
	if rc != 0 {
		t.Fatalf("cmdRun default rc=%d output:\n%s", rc, out)
	}
	if strings.Contains(out, "d0.Setting = 42") {
		t.Errorf("default wiring unexpectedly connected d1:0 to d2:1:\n%s", out)
	}
}

func TestBuildDataOnlyLoaderChunks(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "big.icg")
	var b strings.Builder
	b.WriteString("data T = [")
	for i := 0; i < 140; i++ {
		if i > 0 {
			b.WriteString(", ")
		}
		b.WriteString("1")
	}
	b.WriteString("]\nfunc main() { for { yield(); d0.Setting = T[0] } }\n")
	if err := os.WriteFile(path, []byte(b.String()), 0o644); err != nil {
		t.Fatal(err)
	}
	out := filepath.Join(dir, "loader.ic")
	rc, _ := captureStdout(t, func() int {
		return cmdBuild([]string{"--data-only", "--data-out", out, path})
	})
	if rc != 0 {
		t.Fatalf("cmdBuild --data-only rc=%d", rc)
	}
	chunks, err := filepath.Glob(filepath.Join(dir, "loader.*.ic"))
	if err != nil {
		t.Fatal(err)
	}
	if len(chunks) < 2 {
		t.Fatalf("expected split data-only chunks, found %v", chunks)
	}
	limits := codegen.DefaultLimits
	for _, c := range chunks {
		data, err := os.ReadFile(c)
		if err != nil {
			t.Fatal(err)
		}
		if err := codegen.ValidateWith(string(data), limits); err != nil {
			t.Errorf("chunk %s violates editor limits: %v", filepath.Base(c), err)
		}
		if strings.Contains(string(data), "nan") {
			t.Errorf("chunk %s contains nan:\n%s", filepath.Base(c), data)
		}
	}
}

func TestBuildDataOnlySingleChunkStdout(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "small.icg")
	src := "data T = [10, 20]\nfunc main() { d0.Setting = T[0] }\n"
	if err := os.WriteFile(path, []byte(src), 0o644); err != nil {
		t.Fatal(err)
	}
	rc, out := captureStdout(t, func() int {
		return cmdBuild([]string{"--data-only", "--max-lines", "128", path})
	})
	if rc != 0 {
		t.Fatalf("cmdBuild --data-only rc=%d", rc)
	}
	res, diags, err := ic10.CompileResult(path, []byte(src), ic10.Options{})
	if err != nil || diags.HasErrors() {
		t.Fatalf("compile: %v %v", err, diags.Diags)
	}
	if out != res.Loader {
		t.Errorf("--data-only stdout mismatch:\ngot:\n%s\nwant:\n%s", out, res.Loader)
	}
}
