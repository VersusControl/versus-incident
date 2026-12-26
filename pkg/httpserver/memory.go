package httpserver

import (
	"os"
	"runtime/debug"
	"strconv"
	"strings"

	"github.com/VersusControl/versus-incident/pkg/logging"
)

// goMemoryPercent is the part of the container's memory the Go runtime tries
// to stay within. The rest is for the kernel's connection buffers.
const goMemoryPercent = 70

const (
	// limitedMemory is what the budgets and the connections past the limit use
	// when clients fill all of it. What LargeRead takes is part of objectBudget.
	limitedMemory = smallUploadBudget + largeUploadBudget + objectBudget + arrayBudget + answerBudget + maxOverflow*overflowMemory
	// otherMemory is what the rest of the process needs at most: the alerts in
	// work and what it uses at rest. A test in cmd checks it.
	otherMemory = 228 << 20
	// connectionMemory is one open connection: a request that is being handled, a
	// body that needs no budget, the buffer of the last answer, and the kernel's.
	connectionMemory = heldRequest + freeBody + keptBody + socketMemory
	// overflowMemory is one past the limit: its headers, its goroutine and the
	// kernel's buffers.
	overflowMemory = maxHeaderBytes + 8<<10 + socketMemory
	// heldRequest is a request with as many parts as it may have, its goroutine
	// and the buffers of the connection. A test measures it.
	heldRequest = 44 << 10
	// socketMemory is what the kernel holds for both buffers of a connection and
	// counts towards the container. Linux doubles socketBuffer and lets one more
	// segment in: up to 89 KiB were measured with full buffers.
	socketMemory = 6 * socketBuffer
)

// connectionLimit is how many connections fit into the memory of the container
// next to everything else. Versus is made for 512 MiB and more, so fewer than
// minConnections are never set. Zero is no limit on the memory.
func connectionLimit(container int64) int {
	if container <= 0 {
		return maxConnections
	}
	return int(min(max((container-limitedMemory-otherMemory)/connectionMemory, minConnections), maxConnections))
}

// MemoryLimits returns the memory that is set aside in a container of this size
// for requests and connections, and for the rest of the process. Whoever raises
// a limit has to find the memory for it here.
func MemoryLimits(container int64) (requests, others int64) {
	return limitedMemory + int64(connectionLimit(container))*connectionMemory, otherMemory
}

// containerLimitFiles hold the memory limit of the container, for cgroup v2
// and v1.
var containerLimitFiles = []string{"/sys/fs/cgroup/memory.max", "/sys/fs/cgroup/memory/memory.limit_in_bytes"}

// limitGoMemory makes the garbage collector work to the memory limit of the
// container. Without it the heap may grow to twice what is in use, however
// little memory there is. GOMEMLIMIT, when it is set, takes precedence.
func limitGoMemory() {
	if os.Getenv("GOMEMLIMIT") != "" {
		return
	}
	if limit := containerLimit(containerLimitFiles) / 100 * goMemoryPercent; limit > 0 {
		debug.SetMemoryLimit(limit)
		logging.Debugf("http: the Go memory limit is %d MiB", limit>>20)
	}
}

// containerLimit returns zero when no file names a limit.
func containerLimit(files []string) int64 {
	for _, file := range files {
		content, err := os.ReadFile(file)
		if err != nil {
			continue
		}
		// No limit is "max" in v2 and a number near the largest one in v1.
		limit, err := strconv.ParseInt(strings.TrimSpace(string(content)), 10, 64)
		if err != nil || limit <= 0 || limit > 1<<50 {
			return 0
		}
		return limit
	}
	return 0
}
