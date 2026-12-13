package cloud

import (
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"strings"
)

// LoadJSON reads a JSON state file into dst. Missing files leave dst untouched
// and return nil. A file that cannot be read or parsed is moved aside to
// path+".corrupt" so a later save cannot overwrite the sessions it records,
// and the error wraps ErrStateUnreadable. An empty or whitespace-only file
// counts as unreadable: SaveJSON never writes one, so it means a truncated
// write, and treating it as "no sessions" would forget billed ones.
func LoadJSON[T any](path string, dst *T) error {
	if path == "" {
		return nil
	}
	b, err := readFileNoFollow(path, false)
	if errors.Is(err, os.ErrNotExist) {
		return nil
	}
	if err == nil && len(strings.TrimSpace(string(b))) == 0 {
		err = errors.New("state file is empty")
	}
	if err == nil {
		err = json.Unmarshal(b, dst)
	}
	if err == nil {
		return nil
	}
	if moved, mvErr := moveAside(path); mvErr == nil {
		return fmt.Errorf("%w: %s moved to %s: %v", ErrStateUnreadable, path, moved, err)
	}
	return fmt.Errorf("%w: %s: %v", ErrStateUnreadable, path, err)
}

// SaveJSON writes v atomically to path with mode 0600. Empty path is a no-op.
func SaveJSON(path string, v any) error {
	if path == "" {
		return nil
	}
	return writeFileAtomic(path, v, 0o600)
}
