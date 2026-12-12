package config

import (
	"strings"
	"testing"
)

func TestValidateAppNameAccepts(t *testing.T) {
	for _, name := range []string{
		"exampleapp",
		"my-app-01",
		"abc",
		"shop-eu",
		"shop-12345678",     // 8 digits: shorter than any release timestamp.
		"build-1764700000x", // digits run into letters: not a release id.
		strings.Repeat("a", AppNameMaxLen),
	} {
		err := ValidateAppName(name)
		if err != nil {
			t.Errorf("ValidateAppName(%q) = %v, want nil", name, err)
		}
	}
}

func TestValidateAppNameRejects(t *testing.T) {
	for _, name := range []string{
		"example.com",                        // a domain, not a slug.
		"MyApp",                              // uppercase.
		"a_b",                                // underscore.
		"my app",                             // space.
		"ab",                                 // too short.
		"",                                   // missing.
		strings.Repeat("a", AppNameMaxLen+1), // too long.
		"../../etc",                          // path traversal.
		"-app",                               // leading hyphen: not a DNS label.
		"app-",                               // trailing hyphen.
		"---",                                // hyphens only.
		"shop-1764700000",                    // ends in a release timestamp.
		"shop-1764700000-abc1234",            // ends in a full release id.
	} {
		err := ValidateAppName(name)
		if err == nil {
			t.Errorf("ValidateAppName(%q) = nil, want error", name)
		}
	}
}

func TestValidateAppNameErrorIsActionable(t *testing.T) {
	err := ValidateAppName("example.com")
	if err == nil {
		t.Fatal("expected an error")
	}

	msg := err.Error()
	// The message is UI: it must carry the offending value, the rule, the
	// slug-vs-domain distinction, and a concrete replacement.
	for _, want := range []string{
		`"example.com"`,
		AppNamePattern,
		"app.domain.name",
		"nextdeploy.yml",
		`"example-com"`,
	} {
		if !strings.Contains(msg, want) {
			t.Errorf("error message missing %q:\n%s", want, msg)
		}
	}
}

func TestSlugifyAppName(t *testing.T) {
	for input, want := range map[string]string{
		"example.com":             "example-com",
		"My App":                  "my-app",
		"a__b":                    "a-b",
		".leading.trailing.":      "leading-trailing",
		"x":                       "my-app", // too short to be a valid suggestion.
		"shop-1764700000-abc1234": "shop",   // release-id suffix dropped.
		"":                        "my-app",
	} {
		if got := SlugifyAppName(input); got != want {
			t.Errorf("SlugifyAppName(%q) = %q, want %q", input, got, want)
		}
	}
}

func TestSlugifyAppNameSuggestionIsItselfValid(t *testing.T) {
	// The suggestion appears in an error telling the user what to type — it had
	// better pass the very rule that produced the error.
	for _, input := range []string{
		"example.com",
		"My App",
		strings.Repeat("long.name.", 20),
	} {
		slug := SlugifyAppName(input)

		err := ValidateAppName(slug)
		if err != nil {
			t.Errorf("SlugifyAppName(%q) = %q which is invalid: %v", input, slug, err)
		}
	}
}
