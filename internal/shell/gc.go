package shell

import (
	"os"
	"runtime"
	"runtime/debug"
	"sync"
)

// gcSpare is how much a script may allocate between garbage collections beyond
// Go's default of as much as there is in use.
const gcSpare = 32 << 20

// maxGCPercent makes the first collection happen at gcSpare: the runtime's
// minimum is 4 MB at 100%.
const maxGCPercent = gcSpare / (4 << 20) * 100

// tuneGC makes the garbage collector suit scripts. Most use little memory, but
// allocate a lot in their short life, and by default Go collects whenever they
// allocated 4 MB. The more memory is in use, the closer this is to the default.
// Interactive shells are left alone, as they live long and mostly wait.
var tuneGC = sync.OnceFunc(func() {
	if os.Getenv("GOGC") != "" || os.Getenv("GOMEMLIMIT") != "" {
		return
	}
	percent := maxGCPercent
	debug.SetGCPercent(percent)
	// A finalizer runs after each collection.
	var tune func(*[2]uintptr)
	tune = func(p *[2]uintptr) {
		var stats runtime.MemStats
		runtime.ReadMemStats(&stats)
		if want := gcPercent(stats.NextGC, percent); want < percent*9/10 || want > percent*11/10 {
			percent = want
			debug.SetGCPercent(percent)
		}
		runtime.SetFinalizer(p, tune)
	}
	runtime.SetFinalizer(new([2]uintptr), tune)
})

// gcPercent returns the percentage to set after a collection, given the heap size
// at which the next one would happen with the current percentage.
func gcPercent(next uint64, percent int) int {
	live := next * 100 / uint64(100+percent)
	return min(100+int(gcSpare*100/max(live, 1)), maxGCPercent)
}
