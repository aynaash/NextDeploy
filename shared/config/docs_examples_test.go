package config

import (
	"fmt"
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

	_, err := os.Stat(docsRoot)
	if os.IsNotExist(err) {
		t.Skipf("docs root %s not present", docsRoot)
	}

	// os.DirFS keeps every read scoped under docsRoot.
	docsFS := os.DirFS(docsRoot)
	checked := 0

	err = fs.WalkDir(docsFS, ".", func(path string, entry fs.DirEntry, walkErr error) error {
		if walkErr != nil {
			return walkErr
		}

		if entry.IsDir() || !strings.HasSuffix(entry.Name(), ".md") {
			return nil
		}

		raw, readErr := fs.ReadFile(docsFS, path)
		if readErr != nil {
			return fmt.Errorf("read %s: %w", path, readErr)
		}

		checked += checkDocFile(t, path, string(raw))

		return nil
	})
	if err != nil {
		t.Fatalf("walk docs: %v", err)
	}

	if checked == 0 {
		t.Fatal("expected at least one serverless nextdeploy.yml block in docs")
	}
}

var staleBindingRe = regexp.MustCompile(`process\.env\.(DB|USER_UPLOADS|EMAIL_QUEUE|CHAT_ROOM|PROD_DB_URL)\b`)

// checkDocFile validates every serverless YAML block in one doc (rel is its
// slash-separated path under the docs root) and returns how many it checked.
func checkDocFile(t *testing.T, rel, content string) int {
	t.Helper()

	if strings.HasPrefix(rel, "cloudflare/") {
		if match := staleBindingRe.FindString(content); match != "" {
			t.Errorf("%s references Cloudflare binding via %q instead of globalThis.__nextdeployEnv / getEnv()", rel, match)
		}
	}

	checked := 0

	for idx, blk := range extractYAMLBlocks(content) {
		yamlSrc, ok := prepareServerlessYAML(blk.content)
		if !ok {
			continue
		}

		checked++

		tmp := filepath.Join(t.TempDir(), "nextdeploy.yml")

		err := os.WriteFile(tmp, []byte(yamlSrc), configFileMode)
		if err != nil {
			t.Fatalf("write temp yaml: %v", err)
		}

		_, err = LoadFromPath(tmp)
		if err != nil {
			t.Errorf("%s (yaml block #%d at line %d) failed config validation: %v\n---\n%s",
				rel, idx+1, blk.line, err, blk.content)
		}
	}

	return checked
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
func prepareServerlessYAML(doc string) (string, bool) {
	hasServerless := false
	hasApp := false

	for line := range strings.SplitSeq(doc, "\n") {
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
		return doc, true
	}

	return "version: \"1.0\"\ntarget_type: serverless\napp:\n  name: doc-example\n  environment: production\n" + doc, true
}
