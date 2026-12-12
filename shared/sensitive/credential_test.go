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

// TestRegisterCredentialSkipsValueAlreadyRegistered checks that a credential
// given twice, or first given to Register, is stored once: the short one is
// not listed twice among the whole-word credentials, and the long one is not
// moved from the substring list to the whole-word list.
func TestRegisterCredentialSkipsValueAlreadyRegistered(t *testing.T) {
	Clear()
	t.Cleanup(Clear)

	Register("abcdefghijklmnop")
	RegisterCredential("hunter", "hunter", "abcdefghijklmnop")

	if got := len(secrets.words); got != 1 {
		t.Errorf("whole-word credentials = %v, want hunter once", secrets.words)
	}

	if got := len(secrets.ordered); got != 1 {
		t.Errorf("substring values = %v, want the long value once", secrets.ordered)
	}

	if got := Scrub("hunter xxabcdefghijklmnopyy"); got != "*** xx***yy" {
		t.Fatalf("Scrub = %q, want both credentials redacted", got)
	}
}
