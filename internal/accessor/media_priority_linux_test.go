//go:build linux

package accessor

import (
	"os"
	"os/exec"
	"strconv"
	"strings"
	"testing"
)

// niceFromStat reads the nice value out of a /proc/<pid>/stat line: the 19th
// field, counted past the parenthesised command name, which may hold spaces.
func niceFromStat(t *testing.T, stat string) int {
	t.Helper()
	end := strings.LastIndexByte(stat, ')')
	if end < 0 {
		t.Fatalf("not a /proc stat line: %q", stat)
	}
	fields := strings.Fields(stat[end+1:])
	if len(fields) < 17 {
		t.Fatalf("short /proc stat line: %q", stat)
	}
	nice, err := strconv.Atoi(fields[16])
	if err != nil {
		t.Fatalf("nice field %q: %v", fields[16], err)
	}
	return nice
}

// A background run's child gets a lower CPU priority; a normal one keeps the
// server's.
func TestBackgroundMediaCommandsRunAtLowerPriority(t *testing.T) {
	if _, err := exec.LookPath("sh"); err != nil {
		t.Skip("no sh to run")
	}
	self, err := os.ReadFile("/proc/self/stat")
	if err != nil {
		t.Skipf("no /proc: %v", err)
	}
	own := niceFromStat(t, string(self))

	// The shell sleeps first, so the renice has landed by the time it reads
	// its own entry.
	script := "sleep 0.3; cat /proc/$$/stat"
	output, err := runMediaCommandAt(exec.Command("sh", "-c", script), mediaPriorityBackground)
	if err != nil {
		t.Fatalf("%v: %s", err, output)
	}
	// A process already nicer than that cannot lower its value back down.
	if got, want := niceFromStat(t, string(output)), max(own, backgroundMediaNice); got != want {
		t.Fatalf("background child ran at nice %d, want %d", got, want)
	}

	output, err = runMediaCommandAt(exec.Command("sh", "-c", script), mediaPriorityNormal)
	if err != nil {
		t.Fatalf("%v: %s", err, output)
	}
	if got := niceFromStat(t, string(output)); got != own {
		t.Fatalf("normal child ran at nice %d, want the server's %d", got, own)
	}
}
