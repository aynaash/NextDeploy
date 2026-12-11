// Package scaffold generates a Cloudflare-ready fullstack Next.js starter
// (App Router + Drizzle + better-auth + R2 + Workers AI + proxy.ts guard) from
// embedded templates. It powers `nextdeploy init` when the user opts to scaffold
// a new app rather than deploy their existing one.
//
// The DB layer is pluggable: "d1" (Cloudflare native SQLite), "byo"
// (bring-your-own Postgres via Hyperdrive), or "none" (no database).
// A db-<variant> overlay is written on top of the shared base.
package scaffold

import (
	"embed"
	"encoding/json"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"slices"
	"strings"

	"github.com/aynaash/nextdeploy/v2/cli/internal/cicd"
	"github.com/aynaash/nextdeploy/v2/shared/config"
)

//go:embed all:templates
var tmplFS embed.FS

// DBVariant selects the database layer the template wires up.
type DBVariant string

const (
	DBD1   DBVariant = "d1"
	DBBYO  DBVariant = "byo"  // bring-your-own Postgres via Hyperdrive.
	DBNone DBVariant = "none" // no database.
)

// Platform selects the deployment target platform.
type Platform string

const (
	PlatformCloudflare Platform = "cloudflare"
	PlatformVPS        Platform = "vps"
	PlatformAWS        Platform = "aws"
)

// Options configures a scaffold run.
type Options struct {
	AppName         string
	Platform        Platform
	DBVariant       DBVariant
	EnableGoSidecar bool
	Dir             string // target directory (created if missing).
	// InfraOnly skips starter app pages/package.json/tsconfig/README and writes
	// only deployment infra (nextdeploy.yml, middleware.ts/proxy.ts, lib/env.ts,
	// migrations, CI). Used when scaffolding Cloudflare infra into an existing
	// Next.js app so root app/ pages never shadow an existing src/app/ directory.
	InfraOnly bool
	// NextVersion is the detected Next.js version in package.json (e.g. "^15.1.0",
	// "^16.0.0"). Next 16+ uses proxy.ts; Next 15 and earlier (including the
	// default starter) use middleware.ts.
	NextVersion string
}

// Placeholder strings replaced in every template file.
const (
	appNamePlaceholder      = "__APP_NAME__"
	platformNamePlaceholder = "__PLATFORM_NAME__"
	platformSlugPlaceholder = "__PLATFORM_SLUG__"
	// cfCompatDatePlaceholder becomes config.LatestCFCompatDate, so a new
	// app never starts on a date the first deploy calls OUTDATED.
	cfCompatDatePlaceholder = "__CF_COMPAT_DATE__"
)

// Embedded template roots.
const (
	tmplBase               = "templates/base"
	tmplPlatformCloudflare = "templates/platform-cloudflare"
	tmplPlatformVPS        = "templates/platform-vps"
	tmplPlatformAWS        = "templates/platform-aws"
	tmplDBPrefix           = "templates/db-"
)

const (
	middlewareFile = "middleware.ts"
	proxyFile      = "proxy.ts"

	// dirPerm and filePerm match what a developer's editor would create in a
	// project checkout: owner-writable, group-readable.
	dirPerm  = 0o750
	filePerm = 0o640

	// proxyMinMajor is the first Next.js major that uses proxy.ts.
	proxyMinMajor = 16
	decimalBase   = 10

	sidecarEnabledLine  = "enabled: true # High-performance Go sidecar"
	sidecarDisabledLine = "enabled: false # High-performance Go sidecar"
)

var (
	errAppNameRequired   = errors.New("app name is required")
	errTargetDirRequired = errors.New("target dir is required")
	errUnknownDBVariant  = errors.New("unknown db variant")
	errUnknownPlatform   = errors.New("unknown platform")
)

// platformLayout is the resolved set of template roots and display strings
// for one platform.
type platformLayout struct {
	platform Platform
	name     string
	slug     string
	roots    []string
}

// Scaffold writes the base template plus platform overlays into opts.Dir,
// substituting the app name and platform details. Existing files are never
// overwritten — their paths are returned in `skipped` so the caller can report
// them. Returns the written (created) paths and the skipped (pre-existing) paths,
// both sorted. opts is only read.
func Scaffold(opts *Options) (written, skipped []string, err error) {
	layout, err := resolveLayout(opts)
	if err != nil {
		return nil, nil, err
	}

	copier := newTreeCopier(opts, layout)
	for _, root := range layout.roots {
		rootWritten, rootSkipped, copyErr := copier.copyTree(root)
		if copyErr != nil {
			return nil, nil, copyErr
		}

		written = append(written, rootWritten...)
		skipped = append(skipped, rootSkipped...)
	}

	// For VPS, adjust sidecar setting if explicitly disabled.
	if layout.platform == PlatformVPS && !opts.EnableGoSidecar {
		err = disableGoSidecar(filepath.Join(opts.Dir, "nextdeploy.yml"))
		if err != nil {
			return nil, nil, err
		}
	}

	// The deploy workflow is rendered, not templated.
	wfPath := filepath.Join(opts.Dir, filepath.FromSlash(cicd.WorkflowPath))
	if pathExists(wfPath) {
		skipped = append(skipped, wfPath)
	} else {
		err = writeProjectFile(wfPath, []byte(cicd.RenderDeployWorkflow()))
		if err != nil {
			return nil, nil, err
		}

		written = append(written, wfPath)
	}

	slices.Sort(written)
	slices.Sort(skipped)

	return written, skipped, nil
}

// resolveLayout validates opts and picks the template roots and platform
// display strings.
func resolveLayout(opts *Options) (platformLayout, error) {
	if opts.AppName == "" {
		return platformLayout{}, errAppNameRequired
	}

	if opts.Dir == "" {
		return platformLayout{}, errTargetDirRequired
	}

	platform := opts.Platform
	if platform == "" {
		platform = PlatformCloudflare
	}

	switch platform {
	case PlatformVPS:
		return platformLayout{
			platform: platform,
			name:     "VPS (Self-Hosted)",
			slug:     "vps",
			roots:    []string{tmplBase, tmplPlatformVPS},
		}, nil
	case PlatformAWS:
		return platformLayout{
			platform: platform,
			name:     "AWS Serverless",
			slug:     "aws",
			roots:    []string{tmplBase, tmplPlatformAWS},
		}, nil
	case PlatformCloudflare:
		roots, err := cloudflareRoots(opts)
		if err != nil {
			return platformLayout{}, err
		}

		return platformLayout{platform: platform, name: "Cloudflare Workers", slug: "cloudflare", roots: roots}, nil
	default:
		return platformLayout{}, fmt.Errorf("%w %q (want cloudflare, vps, or aws)", errUnknownPlatform, platform)
	}
}

// cloudflareRoots returns the Cloudflare template roots for the chosen DB
// variant; InfraOnly drops the starter app base.
func cloudflareRoots(opts *Options) ([]string, error) {
	variant := opts.DBVariant
	if variant == "" {
		variant = DBD1
	}

	if variant != DBD1 && variant != DBBYO && variant != DBNone {
		return nil, fmt.Errorf("%w %q (want d1, byo, or none)", errUnknownDBVariant, variant)
	}

	dbRoot := tmplDBPrefix + string(variant)
	if opts.InfraOnly {
		return []string{tmplPlatformCloudflare, dbRoot}, nil
	}

	return []string{tmplBase, tmplPlatformCloudflare, dbRoot}, nil
}

// disableGoSidecar flips the template's sidecar line in nextdeploy.yml. A
// missing file is ignored.
func disableGoSidecar(cfgPath string) error {
	if !pathExists(cfgPath) {
		return nil
	}

	data, err := os.ReadFile(filepath.Clean(cfgPath))
	if err != nil {
		return fmt.Errorf("read %s: %w", cfgPath, err)
	}

	modified := strings.Replace(string(data), sidecarEnabledLine, sidecarDisabledLine, 1)

	return writeProjectFile(cfgPath, []byte(modified))
}

// treeCopier renders embedded template trees into a destination directory.
type treeCopier struct {
	destDir      string
	appName      string
	platformName string
	platformSlug string
	infraOnly    bool
	useProxy     bool
	useSrcDir    bool
}

func newTreeCopier(opts *Options, layout platformLayout) *treeCopier {
	return &treeCopier{
		destDir:      opts.Dir,
		appName:      opts.AppName,
		platformName: layout.name,
		platformSlug: layout.slug,
		infraOnly:    opts.InfraOnly,
		useProxy:     usesProxyConvention(targetNextVersion(opts)),
		useSrcDir:    opts.InfraOnly && hasSrcAppLayout(opts.Dir),
	}
}

func (c *treeCopier) copyTree(root string) (written, skipped []string, err error) {
	walkErr := fs.WalkDir(tmplFS, root, func(tmplPath string, entry fs.DirEntry, err error) error {
		if err != nil {
			return err
		}

		if entry.IsDir() {
			return nil
		}

		writtenPath, skippedPath, copyErr := c.copyFile(root, tmplPath)
		if copyErr != nil {
			return copyErr
		}

		if writtenPath != "" {
			written = append(written, writtenPath)
		}

		if skippedPath != "" {
			skipped = append(skipped, skippedPath)
		}

		return nil
	})
	if walkErr != nil {
		return written, skipped, fmt.Errorf("copy template tree %s: %w", root, walkErr)
	}

	return written, skipped, nil
}

// copyFile renders one template into the project. It returns the path it
// wrote, or the existing path it left alone (both empty when the template
// doesn't apply).
func (c *treeCopier) copyFile(root, tmplPath string) (writtenPath, skippedPath string, err error) {
	rel, err := filepath.Rel(root, tmplPath)
	if err != nil {
		return "", "", fmt.Errorf("relative path of %s: %w", tmplPath, err)
	}

	slashRel := filepath.ToSlash(rel)

	target, skippedPath, skip := c.planTarget(slashRel)
	if skip {
		return "", skippedPath, nil
	}

	if pathExists(target) {
		return "", target, nil
	}

	err = c.writeTemplate(tmplPath, slashRel, target)
	if err != nil {
		return "", "", err
	}

	return target, "", nil
}

// planTarget decides where the template at slashRel lands. When skip is
// true the template is not written; skippedPath is then an existing file to
// report to the user, or empty when the template simply doesn't apply.
func (c *treeCopier) planTarget(slashRel string) (target, skippedPath string, skip bool) {
	if c.infraOnly && (strings.HasPrefix(slashRel, "app/") || slashRel == "README.md") {
		return "", "", true
	}

	if slashRel != middlewareFile {
		return filepath.Join(c.destDir, filepath.FromSlash(slashRel)), "", false
	}

	// If the project already has any Next.js middleware/proxy file, keep it
	// rather than introducing a conflicting sibling.
	existing := findExistingInterceptor(c.destDir)
	if existing != "" {
		return "", existing, true
	}

	return filepath.Join(c.destDir, c.interceptorRel()), "", false
}

// interceptorRel is the project-relative path of the middleware/proxy file.
func (c *treeCopier) interceptorRel() string {
	name := middlewareFile
	if c.useProxy {
		name = proxyFile
	}

	if c.useSrcDir {
		return filepath.Join("src", name)
	}

	return name
}

// render substitutes placeholders and, for the interceptor on Next 16+,
// rewrites middleware.ts into proxy.ts.
func (c *treeCopier) render(src, slashRel string) string {
	out := strings.ReplaceAll(src, appNamePlaceholder, c.appName)
	out = strings.ReplaceAll(out, platformNamePlaceholder, c.platformName)
	out = strings.ReplaceAll(out, platformSlugPlaceholder, c.platformSlug)
	out = strings.ReplaceAll(out, cfCompatDatePlaceholder, config.LatestCFCompatDate)

	if slashRel == middlewareFile && c.useProxy {
		out = renderAsProxyTS(out)
	}

	return out
}

func (c *treeCopier) writeTemplate(tmplPath, slashRel, target string) error {
	data, err := tmplFS.ReadFile(tmplPath)
	if err != nil {
		return fmt.Errorf("read template %s: %w", tmplPath, err)
	}

	return writeProjectFile(target, []byte(c.render(string(data), slashRel)))
}

// writeProjectFile creates path's parent dirs and writes data to it.
func writeProjectFile(path string, data []byte) error {
	cleanPath := filepath.Clean(path)

	err := os.MkdirAll(filepath.Dir(cleanPath), dirPerm)
	if err != nil {
		return fmt.Errorf("create dir for %s: %w", path, err)
	}

	//nolint:gosec // G703: the destination is the project dir the user chose to scaffold into.
	err = os.WriteFile(cleanPath, data, filePerm)
	if err != nil {
		return fmt.Errorf("write %s: %w", path, err)
	}

	return nil
}

// targetNextVersion is the Next.js version the scaffold writes for: the one
// detected in the project, or, for a new project, the range the base
// template's package.json installs.
func targetNextVersion(opts *Options) string {
	if opts.NextVersion != "" || opts.InfraOnly {
		return opts.NextVersion
	}

	return templateNextVersion()
}

// templateNextVersion is the next range the base template's package.json
// installs.
func templateNextVersion() string {
	return nextRangeIn(tmplFS, tmplBase+"/package.json")
}

// nextRangeIn reads dependencies.next from the package.json at path in fsys,
// or returns "" if it can't.
func nextRangeIn(fsys fs.FS, path string) string {
	data, err := fs.ReadFile(fsys, path)
	if err != nil {
		return ""
	}

	var pkg struct {
		Dependencies map[string]string `json:"dependencies"`
	}

	if json.Unmarshal(data, &pkg) != nil {
		return ""
	}

	return pkg.Dependencies["next"]
}

// usesProxyConvention reports whether the target Next.js version uses proxy.ts
// (Next.js 16+) instead of middleware.ts (Next.js 15 and earlier).
func usesProxyConvention(nextVersion string) bool {
	version := strings.TrimSpace(strings.ToLower(nextVersion))
	if version == "" {
		return false // unknown: middleware.ts, which Next.js 16 still accepts.
	}

	if version == "latest" || strings.HasPrefix(version, "canary") {
		return true
	}

	major, ok := leadingMajor(version)

	return ok && major >= proxyMinMajor
}

// leadingMajor extracts the first run of digits from strings like "^16.0.0",
// ">=16", "v16.1.0".
func leadingMajor(version string) (int, bool) {
	major := 0
	foundDigit := false

	for i := range len(version) {
		c := version[i]
		if c >= '0' && c <= '9' {
			major = major*decimalBase + int(c-'0')
			foundDigit = true
		} else if foundDigit {
			break
		}
	}

	return major, foundDigit
}

// hasSrcAppLayout reports whether dir uses a src/app or src/pages layout
// without a root app/ or pages/ directory.
func hasSrcAppLayout(dir string) bool {
	for _, rootDir := range []string{"app", "pages"} {
		if isDir(filepath.Join(dir, rootDir)) {
			return false
		}
	}

	for _, srcDir := range []string{filepath.Join("src", "app"), filepath.Join("src", "pages")} {
		if isDir(filepath.Join(dir, srcDir)) {
			return true
		}
	}

	return false
}

func findExistingInterceptor(dir string) string {
	candidates := []string{
		"middleware.ts", "middleware.js",
		filepath.Join("src", "middleware.ts"), filepath.Join("src", "middleware.js"),
		"proxy.ts", "proxy.js",
		filepath.Join("src", "proxy.ts"), filepath.Join("src", "proxy.js"),
	}
	for _, rel := range candidates {
		candidate := filepath.Join(dir, rel)
		if pathExists(candidate) {
			return candidate
		}
	}

	return ""
}

func pathExists(path string) bool {
	_, err := os.Stat(path)

	return err == nil
}

func isDir(path string) bool {
	info, err := os.Stat(path)

	return err == nil && info.IsDir()
}

func renderAsProxyTS(middlewareSrc string) string {
	out := strings.Replace(middlewareSrc, "// middleware.ts — Next.js middleware", "// proxy.ts — Next.js 16+ proxy", 1)
	out = strings.Replace(out, "export function middleware(", "export default function proxy(", 1)

	return out
}

// TemplateFiles returns the relative paths shipped for a given variant (base +
// overlay), sorted. Used by tests and the init summary.
func TemplateFiles(variant DBVariant) ([]string, error) {
	if variant == "" {
		variant = DBD1
	}

	seen := map[string]bool{}

	for _, root := range []string{tmplBase, tmplPlatformCloudflare, tmplDBPrefix + string(variant)} {
		err := fs.WalkDir(tmplFS, root, func(tmplPath string, entry fs.DirEntry, err error) error {
			if err != nil {
				return err
			}

			if entry.IsDir() {
				return nil
			}

			rel, relErr := filepath.Rel(root, tmplPath)
			if relErr != nil {
				return fmt.Errorf("relative path of %s: %w", tmplPath, relErr)
			}

			seen[rel] = true

			return nil
		})
		if err != nil {
			return nil, fmt.Errorf("list templates in %s: %w", root, err)
		}
	}
	// Rendered, not embedded — but Scaffold does write it, so the init
	// summary must list it.
	seen[filepath.FromSlash(cicd.WorkflowPath)] = true

	out := make([]string, 0, len(seen))
	for k := range seen {
		out = append(out, k)
	}

	slices.Sort(out)

	return out, nil
}
