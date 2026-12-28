// Copyright (c) 2026, the bsh authors.
// See LICENSE for licensing information

//go:build unix

package interp_test

import (
	"context"
	"fmt"
	"strings"
	"syscall"
	"testing"
	"time"

	"github.com/bn4t/bsh/internal/sh/interp"
	"github.com/bn4t/bsh/internal/sh/syntax"
)

// TestSignalTraps sends the test process itself signals, which every
// runner with a trap for them receives, so it isn't parallel: sequential
// tests run before the parallel ones start.
func TestSignalTraps(t *testing.T) {
	tests := []struct{ in, want string }{
		{"trap 'echo got INT' INT; kill -INT $$; echo after; trap - INT", "got INT\nafter\n"},
		{"trap 'echo got TERM; exit 7' TERM; kill -TERM $$; echo not reached", "got TERM\nexit status 7"},
		{"trap 'echo usr1' USR1; sleep 5 & p=$!; (sleep 0.1; kill -USR1 $$) & wait $p; echo wait=$?; kill $p; trap - USR1", fmt.Sprintf("usr1\nwait=%d\n", 128+syscall.SIGUSR1)},
		{"trap '' INT; kill -INT $$; echo survived; trap - INT", "survived\n"},
		{"trap 'echo hup' HUP; trap -p HUP; kill -HUP $$; trap - HUP; trap -p HUP", "trap -- 'echo hup' SIGHUP\nhup\n"},
		{"for i in 1 2; do trap \"echo t$i\" USR1 USR2; kill -USR1 $$; kill -USR2 $$; trap '' USR2; kill -USR2 $$; trap - USR2; done; trap 'echo b' USR1; kill -USR1 $$; trap - USR1", "t1\nt1\nt2\nt2\nb\n"},
	}
	for _, tc := range tests {
		file, err := syntax.NewParser().Parse(strings.NewReader(tc.in), "")
		if err != nil {
			t.Fatal(err)
		}
		var out strings.Builder
		r, err := interp.New(interp.StdIO(nil, &out, &out))
		if err != nil {
			t.Fatal(err)
		}
		ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
		if err := r.Run(ctx, file); err != nil {
			out.WriteString(err.Error())
		}
		cancel()
		if got := out.String(); got != tc.want {
			t.Errorf("%q:\nwant %q\ngot  %q", tc.in, tc.want, got)
		}
	}
}
