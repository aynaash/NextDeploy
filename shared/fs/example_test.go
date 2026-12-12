package fs_test

import (
	"errors"
	"fmt"
	"os"
	"path/filepath"

	ndfs "github.com/aynaash/nextdeploy/v2/shared/fs"
)

// errNotJSON is what the example's Check returns for a file it rejects.
var errNotJSON = errors.New("not JSON")

// ExampleWriteFileAtomic replaces a state file so that readers see either
// the old bytes or the new ones, never half a file. Check vets the fully
// written temp file before it is renamed over the original: when it fails,
// the original is left as it was.
func ExampleWriteFileAtomic() {
	dir, err := os.MkdirTemp("", "atomic-example")
	if err != nil {
		fmt.Println(err)

		return
	}

	defer func() {
		removeErr := os.RemoveAll(dir)
		if removeErr != nil {
			fmt.Println(removeErr)
		}
	}()

	path := filepath.Join(dir, "state.json")

	err = ndfs.WriteFileAtomic(path, []byte(`{"release":"1765000000-abc1234"}`), 0o600, ndfs.AtomicOptions{TempPattern: "", Prepare: nil, Check: nil})
	fmt.Println("first write:", err)

	rejectAll := ndfs.AtomicOptions{TempPattern: "", Prepare: nil, Check: func(string) error { return errNotJSON }}

	err = ndfs.WriteFileAtomic(path, []byte("garbage"), 0o600, rejectAll)
	fmt.Println("rejected write kept the old file:", errors.Is(err, errNotJSON))

	data, err := os.ReadFile(filepath.Clean(path))
	fmt.Println(string(data), err)

	leftovers, err := filepath.Glob(filepath.Join(dir, ".state.json.*"))
	fmt.Println("temp files left:", len(leftovers), err)
	// Output:
	// first write: <nil>
	// rejected write kept the old file: true
	// {"release":"1765000000-abc1234"} <nil>
	// temp files left: 0 <nil>
}
