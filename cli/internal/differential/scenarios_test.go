//go:build differential

package differential

import (
	"bytes"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"os"
	"path/filepath"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"time"
)

// Scenarios only read, or write data owned by the two seeded test users, so
// they are safe to run against a preview deploy (DIFF_TARGET_URL).

const (
	acceptJSON  = "application/json"
	acceptAny   = "*/*"
	acceptImage = "image/avif,image/webp,image/*,*/*;q=0.8"
	acceptSSE   = "text/event-stream"

	jobPollTries = 20
	jobPollEvery = 500 * time.Millisecond
	rateLimitN   = 70
	jobHashChars = 16

	// isrWindow is isrPage's revalidate (frontend/app/routes/isr/page.tsx).
	isrWindow    = 30 * time.Second
	isrPollEvery = 250 * time.Millisecond
	cacheHit     = "HIT"

	// nextCacheHeader is how selectHeaders keys x-nextjs-cache: lower case.
	nextCacheHeader = "x-nextjs-cache"

	notesPath = "/app/notes"
	filesPath = "/app/files"
	jobsPath  = "/app/jobs"
	isrPage   = "/routes/isr"
	jobsQueue = "/api/queue/nextdeploy-frontend-jobs"
)

var (
	errNoMatch  = errors.New("value not found on page")
	errISRReset = errors.New("ISR reset")

	isrStampRE    = regexp.MustCompile(`text-cyan-300 text-sm">([^<]+)<`)
	labStampRE    = regexp.MustCompile(`data-lab="stamp">([^<]+)<`)
	fileLinkRE    = regexp.MustCompile(`href="/app/files/([0-9a-f-]{36})"`)
	staticChunkRE = regexp.MustCompile(`/_next/static/chunks/[A-Za-z0-9._~-]+\.js`)
)

type scenario struct {
	name string
	run  func(obs *observation) error
}

// scenarios lists every scenario in run order. Public pages come from the
// docs index the site itself builds from.
func scenarios(env *harnessEnv) []scenario {
	pages := publicPages(env)
	out := make([]scenario, 0, len(pages)+20)

	for _, path := range pages {
		out = append(out, scenario{name: "page " + path, run: func(obs *observation) error {
			obs.do("GET", get(path))

			return nil
		}})
	}

	return append(out,
		scenario{name: "health stamp", run: healthStamp},
		scenario{name: "not found", run: notFound},
		scenario{name: "redirects", run: redirects},
		scenario{name: "proxy rewrites and matches", run: proxyRules},
		scenario{name: "next.config headers", run: configHeaders},
		scenario{name: "conditional requests", run: conditional},
		scenario{name: "route handler methods", run: methods},
		scenario{name: "streaming route handlers", run: streaming},
		scenario{name: "next/image", run: images},
		scenario{name: "edge guard without a session", run: guard},
		scenario{name: "internal trigger routes", run: internalTriggers},
		scenario{name: "public server actions", run: publicActions},
		scenario{name: "notes server actions", run: notesActions},
		scenario{name: "queue job", run: queueJob},
		scenario{name: "cache isolation between users", run: isolation},
		scenario{name: "ISR revalidateTag", run: isrTag},
		scenario{name: "ISR revalidatePath and time window", run: isrPath},
		scenario{name: "dashboard: Better Auth sign-up, session and sign-out", run: dashboardAuth},
		scenario{name: "dashboard: Better Auth sign-in limit", run: dashboardSignInLimit},
		// Last: it uses up the rate-limit bucket of its own client IP.
		scenario{name: "rate limit", run: rateLimit},
	)
}

func publicPages(env *harnessEnv) []string {
	fixed := []string{
		"/", "/docs", "/videos", "/routes", "/login",
		"/routes/static", isrPage, "/routes/ssr?source=lab", "/routes/streaming",
		"/routes/dynamic/cloudflare", "/routes/dynamic/edge-worker-live",
		"/routes/nested/workers/42?env=edge", "/routes/catch-all/edge/r2/assets/v1",
		"/routes/optional-catch-all", "/routes/optional-catch-all/a/b", "/routes/grouped",
		"/routes/parallel", "/routes/gallery", "/routes/gallery/item/worker-01",
		"/routes/not-found-demo", "/routes/error-demo", "/routes/actions",
		"/api/routes/items/cf-edge-42?check=bindings", "/api/metadata",
		"/robots.txt", "/sitemap.xml", "/manifest.webmanifest", "/llms.txt",
		"/nextdeploy-metadata.json", "/logo.svg", "/favicon.ico", "/icon.png",
		"/lab", "/lab/target",
	}
	pages := slices.Clone(fixed)

	// #nosec G304 -- a file in the repo.
	raw, err := os.ReadFile(filepath.Join(env.frontendDir, "lib", "docs-content.generated.json"))
	if err != nil {
		return pages
	}

	var docs map[string]json.RawMessage
	if json.Unmarshal(raw, &docs) != nil {
		return pages
	}

	slugs := make([]string, 0, len(docs))
	for slug := range docs {
		slugs = append(slugs, "/docs/"+slug)
	}

	slices.Sort(slugs)

	return append(pages, slugs...)
}

func healthStamp(obs *observation) error {
	prb := obs.do("health", get("/api/health").withAccept(acceptJSON))

	var health map[string]any

	err := json.Unmarshal(obs.raw["health"], &health)
	if err != nil {
		return fmt.Errorf("health is not JSON: %w", err)
	}

	for _, key := range []string{"commit", "dirty", "next", "react", "platform"} {
		prb.Facts[key] = fmt.Sprint(health[key])
	}

	return nil
}

func notFound(obs *observation) error {
	for _, path := range []string{
		"/no-such-page", "/docs/no-such-doc", "/routes/not-found-demo?trigger=1",
		"/.env", "/.git/config", "/.well-known/no-such-file", "/_next/static/chunks/no-such-chunk.js",
		"/routes/gallery/item/no-such-item", "/api/no-such-route",
	} {
		obs.do(path, get(path))
	}

	return nil
}

func redirects(obs *observation) error {
	obs.do("redirect()", get("/routes/redirect-demo"))
	obs.do("redirect() RSC", get("/routes/redirect-demo").withAccept(acceptAny).withHeader("RSC", "1"))
	obs.do("route handler 307", get("/api/routes/redirect").withAccept(acceptJSON))
	obs.do("proxy 307", get("/lab/redirect?keep=1"))
	obs.do("proxy 308", get("/lab/redirect-permanent"))
	obs.do("missing cookie, absent", get("/lab/missing-cookie"))
	obs.do("missing cookie, present", get("/lab/missing-cookie").withCookie("lab-consent=1"))

	return nil
}

func proxyRules(obs *observation) error {
	obs.do("rewrite", get("/lab/rewrite"))
	obs.do("has header, matched", get("/lab/has-header").withHeader("X-Lab-Flag", "on"))
	obs.do("has header, unmatched", get("/lab/has-header").withHeader("X-Lab-Flag", "off"))
	obs.do("has cookie, matched", get("/lab/has-cookie").withCookie("lab-flag=on"))
	obs.do("has cookie, unmatched", get("/lab/has-cookie"))
	obs.do("has query, matched", get("/lab/has-query?flag=on"))
	obs.do("has query, unmatched", get("/lab/has-query?flag=no"))
	obs.do("response header", get("/lab/header"))
	obs.do("request header", get("/lab/request-header"))
	obs.do("matcher exclusion", get("/lab/excluded"))
	obs.do("other lab path", get("/lab/anything-else"))
	obs.do("rewrite, RSC", get("/lab/rewrite").withAccept(acceptAny).withHeader("RSC", "1"))

	return nil
}

func configHeaders(obs *observation) error {
	obs.do("/", get("/"))
	obs.do("api", get("/api/health").withAccept(acceptJSON).withRawBody())
	obs.do("public file", get("/logo.svg"))

	chunk := staticChunkRE.Find(obs.raw["/"])
	if chunk == nil {
		return fmt.Errorf("%w: no /_next/static chunk on /", errNoMatch)
	}

	// The chunk name is the same on both sides: one build.
	obs.do("static chunk", get(string(chunk)).withAccept(acceptAny))

	return nil
}

func conditional(obs *observation) error {
	for _, target := range []struct{ label, path string }{
		{"static page", "/routes/static"},
		{"public file", "/logo.png"},
		{"prerendered doc", "/docs"},
	} {
		etag := etagOf(obs, target.path)
		prb := obs.do(target.label+" If-None-Match", get(target.path).withHeader("If-None-Match", etag).withRawBody())
		prb.Facts["has etag"] = strconv.FormatBool(etag != "")
	}

	return nil
}

// etagOf returns the ETag a HEAD of path answers. ETag values are not
// compared (each server computes its own), only how a revalidation with
// one is answered.
func etagOf(obs *observation, path string) string {
	res, _, err := obs.roundTrip(send(http.MethodHead, path, nil, ""))
	if err != nil {
		return ""
	}

	if res.Body.Close() != nil {
		return ""
	}

	return res.Header.Get("ETag")
}

func methods(obs *observation) error {
	body := []byte(`{"hello":"world","n":1}`)

	for _, method := range []string{
		http.MethodGet, http.MethodPost, http.MethodPut, http.MethodPatch,
		http.MethodDelete, http.MethodOptions, http.MethodHead,
	} {
		req := send(method, "/api/routes/methods?x=1&y=two", nil, "").withAccept(acceptJSON)
		if method != http.MethodGet && method != http.MethodHead && method != http.MethodOptions {
			req = send(method, req.path, body, acceptJSON).withAccept(acceptJSON)
		}

		obs.do(method, req)
	}

	obs.do("dynamic param GET", get("/api/routes/items/abc%20def?q=1").withAccept(acceptJSON))
	obs.do("dynamic param POST", send(http.MethodPost, "/api/routes/items/42", body, acceptJSON).withAccept(acceptJSON))

	return nil
}

func streaming(obs *observation) error {
	obs.do("SSE route handler", get("/api/routes/stream").withAccept(acceptSSE).withStream())

	cookie := sessionCookie(obs.side.env.authSecret, userA())
	prompt := []byte(`{"prompt":"what is a worker"}`)
	obs.do("AI stream", send(http.MethodPost, "/app/ai/stream", prompt, acceptJSON).
		withAccept(acceptSSE).withCookie(cookie).withStream())
	obs.do("AI stream without session", send(http.MethodPost, "/app/ai/stream", prompt, acceptJSON).withAccept(acceptAny))

	return nil
}

func images(obs *observation) error {
	image := func(label, query string) {
		prb := obs.do(label, get("/_next/image?"+query).withAccept(acceptImage).withRawBody())
		// Encoders differ in their bytes: status and headers are compared.
		prb.BodyHash = ""
		delete(prb.Facts, "bodyLength")
	}

	image("local png w=64", "url=%2Flogo.png&w=64&q=75")
	image("local png w=256", "url=%2Flogo.png&w=256&q=75")
	image("disallowed width", "url=%2Flogo.png&w=13&q=75")
	image("disallowed quality", "url=%2Flogo.png&w=64&q=50")
	image("missing url", "w=64&q=75")
	image("missing local file", "url=%2Fno-such.png&w=64&q=75")
	image("disallowed remote host", "url="+url.QueryEscape("https://example.com/a.png")+"&w=64&q=75")
	image("protocol-relative url", "url="+url.QueryEscape("//example.com/a.png")+"&w=64&q=75")

	if obs.side.env.network {
		image("allowed remote host", "url="+url.QueryEscape("https://i.ytimg.com/vi/aqz-KE-bpKQ/hqdefault.jpg")+"&w=64&q=75")
	}

	return nil
}

// outcome classifies an auth answer by where it sends the user, not how.
func outcome(prb *probe) string {
	switch {
	case prb.Status >= http.StatusMultipleChoices && prb.Status < http.StatusBadRequest:
		location, _, _ := strings.Cut(prb.Headers["location"], "?")

		return "redirect:" + location
	case prb.Status == http.StatusUnauthorized:
		return "unauthorized"
	default:
		return strconv.Itoa(prb.Status)
	}
}

func guard(obs *observation) error {
	forged := sessionCookie("wrong-secret", userA())

	for _, attempt := range []struct {
		label string
		req   *request
	}{
		{"page, html", get(notesPath)},
		{"page, json", get(notesPath).withAccept(acceptJSON)},
		{"overview, html", get("/app")},
		{"download, no session", get("/app/files/00000000-0000-0000-0000-000000000000").withAccept(acceptAny)},
		{"page, forged cookie", get(notesPath).withCookie(forged)},
		{"page, RSC", get(notesPath).withAccept(acceptAny).withHeader("RSC", "1")},
	} {
		prb := obs.do(attempt.label, attempt.req)
		prb.Facts["outcome"] = outcome(prb)
	}

	return nil
}

func internalTriggers(obs *observation) error {
	batch := []byte(`{"queue":"nextdeploy-frontend-jobs","messages":[]}`)
	empty := []byte(`{}`)

	obs.do("queue, no header", send(http.MethodPost, jobsQueue, batch, acceptJSON).withAccept(acceptJSON))
	obs.do("queue, forged header", send(http.MethodPost, jobsQueue, batch, acceptJSON).
		withAccept(acceptJSON).withHeader("X-Nextdeploy-Internal", "forged"))
	obs.do("cron, no header", send(http.MethodPost, "/api/cron", empty, acceptJSON).withAccept(acceptJSON))
	obs.do("cron, encoded path", send(http.MethodPost, "/api/%63ron", empty, acceptJSON).withAccept(acceptJSON))

	return nil
}

// submission is a form post the way a browser without JavaScript sends it.
type submission struct {
	label  string
	path   string
	cookie string
	form   *htmlForm
	values map[string]string
	file   *formFile
}

func submit(obs *observation, sub *submission) error {
	body, contentType, err := multipartForm(sub.form, sub.values, sub.file)
	if err != nil {
		return err
	}

	obs.do(sub.label, send(http.MethodPost, sub.path, body, contentType).
		withCookie(sub.cookie).withHeader("Origin", obs.side.base))

	return nil
}

func isCreateNoteForm(form *htmlForm) bool { return form.has("body", "") && !form.has("id", "") }

func publicActions(obs *observation) error {
	obs.do("actions page", get("/routes/actions"))

	echo, err := findForm(obs.raw["actions page"], func(form *htmlForm) bool { return form.has("message", "") })
	if err != nil {
		return fmt.Errorf("echo form: %w", err)
	}

	err = submit(obs, &submission{
		label: "echo action", path: "/routes/actions", cookie: "", form: echo,
		values: map[string]string{"message": "hello differential"}, file: nil,
	})
	if err != nil {
		return err
	}

	obs.fact("echoed", strconv.FormatBool(strings.Contains(string(obs.raw["echo action"]), "hello differential")))

	cookieForm, err := findForm(obs.raw["actions page"], func(form *htmlForm) bool {
		return form.has("value", "") && !form.has("message", "")
	})
	if err != nil {
		return fmt.Errorf("cookie form: %w", err)
	}

	return submit(obs, &submission{
		label: "cookie action", path: "/routes/actions", cookie: "", form: cookieForm,
		values: map[string]string{"value": "differential"}, file: nil,
	})
}

func notesActions(obs *observation) error {
	cookie := sessionCookie(obs.side.env.authSecret, userA())
	text := "differential note " + obs.side.env.runID

	obs.do("notes page", get(notesPath).withCookie(cookie))

	create, err := findForm(obs.raw["notes page"], isCreateNoteForm)
	if err != nil {
		return fmt.Errorf("create form: %w", err)
	}

	err = submit(obs, &submission{
		label: "create note", path: notesPath, cookie: cookie, form: create,
		values: map[string]string{"body": text}, file: nil,
	})
	if err != nil {
		return err
	}

	obs.do("notes after create", get(notesPath).withCookie(cookie))

	page := obs.raw["notes after create"]
	obs.fact("note visible after create", strconv.FormatBool(strings.Contains(string(page), text)))

	noteAt := bytes.Index(page, []byte(text))
	if noteAt < 0 {
		return fmt.Errorf("%w: created note", errNoMatch)
	}

	// The delete form right after the note's text belongs to it.
	del, err := findForm(page[noteAt:], func(form *htmlForm) bool {
		return form.has("id", "") && !form.has("body", "") && !form.has("kind", "")
	})
	if err != nil {
		return fmt.Errorf("delete form: %w", err)
	}

	err = submit(obs, &submission{label: "delete note", path: notesPath, cookie: cookie, form: del, values: nil, file: nil})
	if err != nil {
		return err
	}

	obs.do("notes after delete", get(notesPath).withCookie(cookie))
	obs.fact("note visible after delete", strconv.FormatBool(strings.Contains(string(obs.raw["notes after delete"]), text)))

	return nil
}

func queueJob(obs *observation) error {
	cookie := sessionCookie(obs.side.env.authSecret, userA())
	input := "queue input " + obs.side.env.runID

	obs.do("jobs page", get(jobsPath).withCookie(cookie))

	form, err := findForm(obs.raw["jobs page"], func(form *htmlForm) bool { return form.has("kind", "echo") })
	if err != nil {
		return fmt.Errorf("enqueue form: %w", err)
	}

	err = submit(obs, &submission{
		label: "enqueue", path: jobsPath, cookie: cookie, form: form,
		values: map[string]string{"input": input}, file: nil,
	})
	if err != nil {
		return err
	}

	// frontend/lib/lab/jobs.ts: an echo job's result names its input's hash.
	sum := sha256.Sum256([]byte(input))
	want := "processed by queue consumer · sha256=" + hex.EncodeToString(sum[:])[:jobHashChars]
	processed := false

	for range jobPollTries {
		time.Sleep(jobPollEvery)

		body, getErr := pageText(obs, jobsPath, cookie)
		if getErr != nil {
			return getErr
		}

		if strings.Contains(body, want) {
			processed = true

			break
		}
	}

	obs.fact("job processed by the consumer", strconv.FormatBool(processed))

	return nil
}

// pageText fetches a page without recording a probe: polling, and checks
// whose timing would make the response headers differ for no reason.
func pageText(obs *observation, path, cookie string) (string, error) {
	res, started, err := obs.roundTrip(get(path).withCookie(cookie))
	if err != nil {
		return "", err
	}

	body, _, err := readTimed(res.Body, started)

	return string(body), errors.Join(err, res.Body.Close())
}

func isolation(obs *observation) error {
	env := obs.side.env
	cookieA := sessionCookie(env.authSecret, userA())
	cookieB := sessionCookie(env.authSecret, userB())
	secret := "secret-of-user-a-" + env.runID
	fileName := "a-private-" + env.runID + ".txt"

	err := isolationSetup(obs, cookieA, secret, fileName)
	if err != nil {
		return err
	}

	leaks := func(page string) bool {
		return strings.Contains(page, secret) || strings.Contains(page, fileName) || strings.Contains(page, userAEmail)
	}

	// Each page as A, then as B: B must never get A's data, whatever caches
	// sit in between.
	for _, path := range []string{notesPath, "/app", filesPath, jobsPath, "/api/routes/items/shared"} {
		obs.do("A "+path, get(path).withCookie(cookieA))
		obs.do("B "+path, get(path).withCookie(cookieB))
		obs.fact("B leaks A on "+path, strconv.FormatBool(leaks(string(obs.raw["B "+path]))))
	}

	// A public ISR page: only whether it leaks. Its cache state depends on
	// how long ago the build ran, which the ISR scenario covers.
	for _, cookie := range []string{cookieA, cookieB} {
		page, pageErr := pageText(obs, isrPage, cookie)
		if pageErr != nil {
			return pageErr
		}

		if cookie == cookieB {
			obs.fact("B leaks A on "+isrPage, strconv.FormatBool(leaks(page)))
		}
	}

	obs.fact("A sees own note", strconv.FormatBool(strings.Contains(string(obs.raw["A "+notesPath]), secret)))

	link := fileLinkRE.FindSubmatch(obs.raw["A files after upload"])
	if link == nil {
		return fmt.Errorf("%w: A's file link", errNoMatch)
	}

	download := "/app/files/" + string(link[1])
	obs.do("A downloads", get(download).withAccept(acceptAny).withCookie(cookieA).withRawBody())
	obs.do("B downloads A's file", get(download).withAccept(acceptAny).withCookie(cookieB))

	return nil
}

// isolationSetup has user A create a note holding secret and upload a file.
func isolationSetup(obs *observation, cookieA, secret, fileName string) error {
	obs.do("A notes", get(notesPath).withCookie(cookieA))

	create, err := findForm(obs.raw["A notes"], isCreateNoteForm)
	if err != nil {
		return fmt.Errorf("create form: %w", err)
	}

	err = submit(obs, &submission{
		label: "A creates note", path: notesPath, cookie: cookieA, form: create,
		values: map[string]string{"body": secret}, file: nil,
	})
	if err != nil {
		return err
	}

	obs.do("A files", get(filesPath).withCookie(cookieA))

	upload, err := findForm(obs.raw["A files"], func(form *htmlForm) bool { return form.has("file", "") })
	if err != nil {
		return fmt.Errorf("upload form: %w", err)
	}

	err = submit(obs, &submission{
		label: "A uploads file", path: filesPath, cookie: cookieA, form: upload, values: nil,
		file: &formFile{Field: "file", Name: fileName, ContentType: "text/plain", Data: []byte("private bytes of user A\n")},
	})
	if err != nil {
		return err
	}

	obs.do("A files after upload", get(filesPath).withCookie(cookieA))

	page := obs.raw["A files after upload"]
	obs.fact("A sees own upload", strconv.FormatBool(fileLinkRE.Match(page) && strings.Contains(string(page), fileName)))

	return nil
}

// stampOf requests path as label and returns the stamp stampRE finds in it.
func stampOf(obs *observation, label, path string, stampRE *regexp.Regexp) string {
	prb := obs.do(label, get(path))

	match := stampRE.FindSubmatch(obs.raw[label])
	if match == nil {
		prb.Facts["stamp"] = "missing"

		return ""
	}

	return string(match[1])
}

func isrTag(obs *observation) error {
	first := stampOf(obs, "first", "/lab/tagged", labStampRE)
	second := stampOf(obs, "second", "/lab/tagged", labStampRE)

	obs.do("revalidateTag", send(http.MethodPost, "/lab/revalidate", nil, "").withAccept(acceptJSON))

	third := stampOf(obs, "after revalidateTag", "/lab/tagged", labStampRE)
	fourth := stampOf(obs, "again", "/lab/tagged", labStampRE)

	obs.fact("stamp found", strconv.FormatBool(first != ""))
	obs.fact("cached between requests", strconv.FormatBool(first == second))
	obs.fact("changed after revalidateTag", strconv.FormatBool(second != third))
	obs.fact("cached after regeneration", strconv.FormatBool(third == fourth))

	return nil
}

// isrPath checks revalidatePath and the time window of isrPage
// (revalidate = 30). Each step waits for the cache state it checks, seen in
// the answers, never for a guessed time, and starts from an entry this
// scenario rendered: whatever the build, earlier scenarios or an earlier run
// (DIFF_REUSE=1: next start keeps its regenerations in .next) left behind
// is dropped first.
func isrPath(obs *observation) error {
	err := isrReset(obs)
	if err != nil {
		return err
	}

	first := stampOf(obs, "first", isrPage, isrStampRE)
	second := stampOf(obs, "second", isrPage, isrStampRE)

	obs.do("revalidatePath", send(http.MethodPost, "/api/routes/revalidate", nil, "").withAccept(acceptJSON))

	third := stampOf(obs, "after revalidatePath", isrPage, isrStampRE)
	// The entry the window counts from was stored before this answer ended.
	renderedBy := time.Now()
	fourth := stampOf(obs, "after revalidatePath, again", isrPage, isrStampRE)

	obs.fact("cached between requests", strconv.FormatBool(first == second))
	obs.fact("changed after revalidatePath", strconv.FormatBool(second != third))
	obs.fact("stable after regeneration", strconv.FormatBool(third == fourth))

	time.Sleep(time.Until(renderedBy.Add(isrWindow)))

	deadline := time.Now().Add(obs.side.env.isrWait)
	// The first answer that is no longer a fresh hit: stale, and it starts
	// the background regeneration.
	stale := stampOfPolled(obs, "after window (stale)", deadline, func(prb *probe, _ string) bool {
		return prb.Headers[nextCacheHeader] != cacheHit
	})
	// The first answer with the regenerated page.
	regenerated := stampOfPolled(obs, "after background regeneration", deadline, func(_ *probe, stamp string) bool {
		return stamp != stale
	})

	obs.fact("stale answer after window", strconv.FormatBool(fourth == stale))
	obs.fact("regenerated after window", strconv.FormatBool(stale != regenerated))

	return nil
}

// isrReset drops isrPage's cache entry and has it rendered again, without
// recording probes: after it the side holds a fresh entry (x-nextjs-cache:
// HIT) this run rendered.
func isrReset(obs *observation) error {
	res, _, err := obs.roundTrip(send(http.MethodPost, "/api/routes/revalidate", nil, "").withAccept(acceptJSON))
	if err != nil {
		return fmt.Errorf("ISR reset: %w", err)
	}

	err = errors.Join(drain(res), res.Body.Close())
	if err != nil {
		return fmt.Errorf("ISR reset: %w", err)
	}

	if res.StatusCode != http.StatusOK {
		return fmt.Errorf("%w: revalidatePath answered %d", errISRReset, res.StatusCode)
	}

	deadline := time.Now().Add(obs.side.env.isrWait)

	for {
		res, _, err = obs.roundTrip(get(isrPage))
		if err != nil {
			return fmt.Errorf("ISR reset: %w", err)
		}

		state := res.Header.Get("X-Nextjs-Cache")

		err = errors.Join(drain(res), res.Body.Close())
		if err != nil {
			return fmt.Errorf("ISR reset: %w", err)
		}

		if state == cacheHit {
			return nil
		}

		if !time.Now().Before(deadline) {
			return fmt.Errorf("%w: %s still answers x-nextjs-cache %q", errISRReset, isrPage, state)
		}

		time.Sleep(isrPollEvery)
	}
}

func drain(res *http.Response) error {
	_, err := io.Copy(io.Discard, res.Body)
	if err != nil {
		return fmt.Errorf("read body: %w", err)
	}

	return nil
}

// stampOfPolled requests isrPage as label until done accepts the answer or
// the deadline passes, and keeps only that last answer as the probe: what is
// compared is the state each side reached, not how many requests it took.
func stampOfPolled(obs *observation, label string, deadline time.Time, done func(prb *probe, stamp string) bool) string {
	for {
		prb := obs.do(label, get(isrPage))

		stamp := ""
		if match := isrStampRE.FindSubmatch(obs.raw[label]); match != nil {
			stamp = string(match[1])
		} else {
			prb.Facts["stamp"] = "missing"
		}

		if done(prb, stamp) || !time.Now().Before(deadline) {
			return stamp
		}

		obs.Probes = obs.Probes[:len(obs.Probes)-1]

		time.Sleep(isrPollEvery)
	}
}

func rateLimit(obs *observation) error {
	limited := 0
	first := 0

	for attempt := range rateLimitN {
		number := strconv.Itoa(attempt)

		prb := obs.do("request "+number, get("/api/routes/methods?n="+number).withAccept(acceptJSON))
		if prb.Status == http.StatusTooManyRequests {
			limited++

			if first == 0 {
				first = attempt + 1
			}
		}
	}

	// The probes would repeat one difference 70 times; the facts say it once.
	obs.Probes = nil
	obs.fact("requests answered 429", strconv.FormatBool(limited > 0))
	obs.fact("first 429 at request", strconv.Itoa(first))

	return nil
}
