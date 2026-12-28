package shell

import (
	"context"
	"fmt"
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/bn4t/bsh/internal/history"
)

func benchShell(b *testing.B, rows int) *Shell {
	b.Helper()
	path := filepath.Join(b.TempDir(), "h.db")
	h, err := history.Open(path)
	if err != nil {
		b.Fatal(err)
	}
	ctx := context.Background()
	start := time.Now().Add(-time.Duration(rows) * time.Second)
	for i := range rows {
		cmds := []string{"git status", "ls -la", "cd ~/code/bsh", "go test ./...", "vim main.go", "docker ps", "kubectl get pods -n kube-system"}
		h.Add(ctx, history.Entry{Command: fmt.Sprintf("%s %d", cmds[i%len(cmds)], i%5000), Cwd: "/tmp", StartedAt: start.Add(time.Duration(i) * time.Second)})
	}
	h.Close()
	sh, err := New(Options{Interactive: true, HistoryPath: path, NoRC: true})
	if err != nil {
		b.Fatal(err)
	}
	b.Cleanup(sh.Close)
	return sh
}

func BenchmarkInteractive(b *testing.B) {
	sh := benchShell(b, 50_000)
	hist := sh.editorHistory()
	b.Run("highlight", func(b *testing.B) {
		for b.Loop() {
			sh.highlight(`for f in *.go; do grep -n "func" "$f" | head -3 > /tmp/out; done`)
		}
	})
	b.Run("suggest", func(b *testing.B) {
		for b.Loop() {
			hist.Suggest("kubectl get p")
		}
	})
	b.Run("suggest-miss", func(b *testing.B) {
		for b.Loop() {
			hist.Suggest("zzz")
		}
	})
	b.Run("prompt", func(b *testing.B) {
		for b.Loop() {
			sh.prompt()
		}
	})
	b.Run("first-key", func(b *testing.B) {
		for b.Loop() {
			sh.cmdCache = &commandCache{}
			sh.highlight("g")
		}
	})
	dir := b.TempDir()
	for i := range 20_000 {
		if err := os.WriteFile(filepath.Join(dir, fmt.Sprintf("file%05d", i)), nil, 0o600); err != nil {
			b.Fatal(err)
		}
	}
	b.Run("suggest-file", func(b *testing.B) {
		for b.Loop() {
			sh.suggestMore("cat " + dir + "/file123")
		}
	})
	b.Run("complete-files", func(b *testing.B) {
		for b.Loop() {
			sh.complete("cat "+dir+"/", 5+len(dir))
		}
	})
	b.Run("complete-cmd", func(b *testing.B) {
		for b.Loop() {
			sh.complete("gi", 2)
		}
	})
	b.Run("execLine", func(b *testing.B) {
		ctx := context.Background()
		i := 0
		for b.Loop() {
			i++
			sh.execLine(ctx, fmt.Sprintf("x=%d", i))
		}
	})
}

func BenchmarkStartup(b *testing.B) {
	path := filepath.Join(b.TempDir(), "h.db")
	for b.Loop() {
		sh, err := New(Options{Interactive: true, HistoryPath: path, NoRC: true})
		if err != nil {
			b.Fatal(err)
		}
		sh.prompt()
		sh.Close()
	}
}
