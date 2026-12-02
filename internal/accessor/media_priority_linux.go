//go:build linux

package accessor

import "syscall"

// backgroundMediaNice is the nice value background ffmpeg runs get: request
// handling and uploads win the CPU when they want it, and the backfill still
// uses whatever is idle.
const backgroundMediaNice = 10

// lowerProcessPriority renices a child right after it starts. ffmpeg creates
// its decoding threads later, once it has opened its input, and they inherit
// the value. A failure only means the work runs at normal priority, as it did
// before, so it is not reported.
func lowerProcessPriority(pid int) {
	_ = syscall.Setpriority(syscall.PRIO_PROCESS, pid, backgroundMediaNice)
}
