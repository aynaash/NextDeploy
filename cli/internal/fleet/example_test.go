package fleet_test

import (
	"errors"
	"fmt"
	"time"

	"github.com/aynaash/nextdeploy/v2/cli/internal/fleet"
)

// ExampleNewReleaseID builds the id every server in a fleet deploy shares:
// unix seconds, a dash and the first 7 characters of the commit. Outside a
// git checkout, or with a commit that is not a plain hash, it says "nogit".
func ExampleNewReleaseID() {
	deployedAt := time.Date(2025, 12, 6, 5, 46, 40, 0, time.UTC)

	fmt.Println(fleet.NewReleaseID(deployedAt, "ABC1234DEF5678"))
	fmt.Println(fleet.NewReleaseID(deployedAt, ""))
	fmt.Println(fleet.NewReleaseID(deployedAt, "not a sha"))
	// Output:
	// 1765000000-abc1234
	// 1765000000-nogit
	// 1765000000-nogit
}

// ExampleValidateReleaseID rejects anything that is not a release id before
// any server is touched: the daemon turns the id into a directory name.
func ExampleValidateReleaseID() {
	for _, id := range []string{"1765000000-abc1234", "../../etc", "1765000000-ABC1234"} {
		err := fleet.ValidateReleaseID(id)
		fmt.Printf("%-20s valid=%v\n", id, !errors.Is(err, fleet.ErrInvalidReleaseID))
	}
	// Output:
	// 1765000000-abc1234   valid=true
	// ../../etc            valid=false
	// 1765000000-ABC1234   valid=false
}
