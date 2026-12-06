package config

import (
	"io/fs"
	"os"
	"path/filepath"
	"regexp"
	"strings"
	"testing"
)

// TestDocsYAMLConfigsValid parses every nextdeploy.yml YAML fence under
// frontend/content/docs/ that declares a `serverless:` block through
// LoadFromPath (which enforces yaml.Decoder KnownFields(true) and
// ValidateCloudflareConfig), and guards Cloudflare docs against stale
// `process.env.<BINDING>` snippets.
func TestDocsYAMLConfigsValid(t *testing.T) {
	docsRoot := filepath.Join("..", "..", "frontend", "content", "docs")
	if _, err := os.Stat(docsRoot); os.IsNotExist(err) {
		t.Skipf("docs root %s not present", docsRoot)
	}

	staleBindingRe := regexp.MustCompile(`process\.env\.(DB|USER_UPLOADS|EMAIL_QUEUE|CHAT_ROOM|PROD_DB_URL)\b`)

	checked := 0

	err := filepath.WalkDir(docsRoot, func(path string, d fs.DirEntry, walkErr error) error {
		if walkErr != nil {
			return walkErr
		}

		if d.IsDir() || !strings.HasSuffix(d.Name(), ".md") {
			return nil
		}

		raw, err := os.ReadFile(path) // #nosec G304 — test scanning repo docs
		if err != nil {
			return err
		}

		content := string(raw)
		rel, _ := filepath.Rel(docsRoot, path)

		if strings.HasPrefix(rel, "cloudflare"+string(filepath.Separator)) {
			if match := staleBindingRe.FindString(content); match != "" {
				t.Errorf("%s references Cloudflare binding via %q instead of globalThis.__nextdeployEnv / getEnv()", rel, match)
			}
		}

		blocks := extractYAMLBlocks(content)
		for idx, blk := range blocks {
			yamlSrc, ok := prepareServerlessYAML(blk.content)
			if !ok {
				continue
			}

			checked++

			tmp := filepath.Join(t.TempDir(), "nextdeploy.yml")
			err := os.WriteFile(tmp, []byte(yamlSrc), 0o600)
			if err != nil {
				t.Fatalf("write temp yaml: %v", err)
			}

			if _, err := LoadFromPath(tmp); err != nil {
				t.Errorf("%s (yaml block #%d at line %d) failed config validation: %v\n---\n%s",
					rel, idx+1, blk.line, err, blk.content)
			}
		}

		return nil
	})
	if err != nil {
		t.Fatalf("walk docs: %v", err)
	}

	if checked == 0 {
		t.Fatal("expected at least one serverless nextdeploy.yml block in docs")
	}
}

type yamlBlock struct {
	line    int
	content string
}

func extractYAMLBlocks(md string) []yamlBlock {
	lines := strings.Split(md, "\n")

	var out []yamlBlock

	inFence := false
	startLine := 0

	var buf []string

	for i, line := range lines {
		trimmed := strings.TrimSpace(line)
		if !inFence {
			if trimmed == "```yaml" || trimmed == "```yml" {
				inFence = true
				startLine = i + 2
				buf = nil
			}

			continue
		}

		if trimmed == "```" {
			out = append(out, yamlBlock{line: startLine, content: strings.Join(buf, "\n") + "\n"})
			inFence = false
			buf = nil

			continue
		}

		buf = append(buf, line)
	}

	return out
}

// prepareServerlessYAML returns a complete nextdeploy.yml document for any YAML
// fence containing a top-level `serverless:` block (skipping GitHub Actions
// workflows or ellipsis excerpts).
func prepareServerlessYAML(y string) (string, bool) {
	hasServerless := false
	hasApp := false

	for line := range strings.SplitSeq(y, "\n") {
		if strings.HasPrefix(line, "serverless:") {
			hasServerless = true
		}

		if strings.HasPrefix(line, "app:") {
			hasApp = true
		}

		if strings.HasPrefix(line, "jobs:") || strings.Contains(line, "# ...") || strings.TrimSpace(line) == "..." {
			return "", false
		}
	}

	if !hasServerless {
		return "", false
	}

	if hasApp {
		return y, true
	}

	return "version: \"1.0\"\ntarget_type: serverless\napp:\n  name: doc-example\n  environment: production\n" + y, true
}
