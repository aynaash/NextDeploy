package sensitive

import "testing"

// TestRegisterCredentialRedactsShortSecretAsWord checks that a 6-character
// credential is scrubbed where it stands alone, but not where it is part of
// a longer word, and that an ordinary short value given to Register stays.
func TestRegisterCredentialRedactsShortSecretAsWord(t *testing.T) {
	Clear()
	t.Cleanup(Clear)

	RegisterCredential("hunter", "abc")
	Register("production")

	cases := map[string]string{
		"login hunter rejected":    "login *** rejected",
		"hunter":                   "***",
		"hunter2 and hunters stay": "hunter2 and hunters stay",
		"(hunter) at end hunter":   "(***) at end ***",
		"env production, code abc": "env production, code abc",
		"user=u;hunter;host=db":    "user=u;***;host=db",
	}

	for in, want := range cases {
		if got := Scrub(in); got != want {
			t.Errorf("Scrub(%q) = %q, want %q", in, got, want)
		}
	}
}

// TestRegisterCredentialLongValueIsSubstring checks that a long credential
// is scrubbed anywhere, as Register does.
func TestRegisterCredentialLongValueIsSubstring(t *testing.T) {
	Clear()
	t.Cleanup(Clear)

	RegisterCredential("abcdefghijklmnop")

	if got := Scrub("xxabcdefghijklmnopyy"); got != "xx***yy" {
		t.Fatalf("Scrub = %q, want the long credential redacted inside a word", got)
	}
}
