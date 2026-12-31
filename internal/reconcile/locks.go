package reconcile

import (
	"os"
	"path/filepath"
	"strings"

	"github.com/leodnlv/vteam/internal/lock"
	"github.com/leodnlv/vteam/internal/runstate"
)

// BreakStaleLocks removes the project's stale locks and returns their directory names.
func BreakStaleLocks(state string) ([]string, error) {
	entries, err := os.ReadDir(runstate.LocksDir(state))
	if err != nil {
		return nil, err
	}
	var broken []string
	for _, e := range entries {
		name, isLock := strings.CutSuffix(e.Name(), ".lock")
		if isLock && lock.BreakStale(filepath.Join(runstate.LocksDir(state), name)) {
			broken = append(broken, e.Name())
		}
	}
	return broken, nil
}
