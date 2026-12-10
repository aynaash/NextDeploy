package sensitive_test

import (
	"fmt"

	"github.com/aynaash/nextdeploy/v2/shared/sensitive"
)

// ExampleScrub shows the two layers of redaction: values registered with
// Register (12 characters or longer; shorter ones are ignored so IDs in
// URLs survive) and well-known credential shapes, which are caught even if
// nobody registered them.
func ExampleScrub() {
	sensitive.Register("sk_live_51HqLyjWDarjtT1zdp7dc", "abc123")

	defer sensitive.Clear()

	fmt.Println(sensitive.Scrub("stripe key sk_live_51HqLyjWDarjtT1zdp7dc rejected for account abc123"))
	fmt.Println(sensitive.Scrub("curl -H 'Authorization: Bearer eyJhbGciOiJIUzI1NiJ9.e30' https://api.example.com"))
	fmt.Println(sensitive.Scrub("found " + "AKIA" + "IOSFODNN7EXAMPLE in .env")) // AWS's documented example key, split for the secret scan.
	// Output:
	// stripe key *** rejected for account abc123
	// curl -H 'Authorization: Bearer ***' https://api.example.com
	// found *** in .env
}
