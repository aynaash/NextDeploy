package config

import (
	"testing"

	"gopkg.in/yaml.v3"
)

func TestDeletesStaleSecrets(t *testing.T) {
	t.Parallel()

	cases := []struct {
		name string
		yaml string
		want bool
	}{
		{name: "unset", yaml: "engine: auto\n", want: false},
		{name: "new name", yaml: "delete_stale_secrets: true\n", want: true},
		{name: "old name", yaml: "allow_secret_wipe: true\n", want: true},
		{name: "both off", yaml: "delete_stale_secrets: false\nallow_secret_wipe: false\n", want: false},
	}

	for _, testCase := range cases {
		t.Run(testCase.name, func(t *testing.T) {
			t.Parallel()

			var cfg CloudflareConfig

			err := yaml.Unmarshal([]byte(testCase.yaml), &cfg)
			if err != nil {
				t.Fatalf("unmarshal: %v", err)
			}

			if got := cfg.DeletesStaleSecrets(); got != testCase.want {
				t.Errorf("DeletesStaleSecrets() = %v, want %v", got, testCase.want)
			}
		})
	}

	var block *CloudflareConfig
	if block.DeletesStaleSecrets() {
		t.Error("a nil block must delete nothing")
	}
}
