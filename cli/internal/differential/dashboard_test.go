//go:build differential

package differential

import (
	"encoding/json"
	"maps"
	"net/http"
	"slices"
	"strconv"
	"strings"
)

// The test dashboard (/dashboard) signs people in with Better Auth on D1.
// These scenarios drive it the way a browser does, through /api/auth/*, and
// send back the session cookie the app set. Better Auth's bodies carry
// random ids, tokens and times, so its probes are compared by status, cookie
// names and the facts below rather than by body.

const (
	dashboardPath   = "/dashboard"
	dashboardSignIn = "/dashboard/sign-in"
	dashboardEmail  = "dashboard@example.test"
	dashboardPass   = "differential-password"
	inviteHeader    = "X-Invite-Code"
	// signInLimit is Better Auth's customRules["/sign-in/email"].max.
	signInLimit = 5
)

// jsonObject encodes string pairs as a JSON object, keys in sorted order.
func jsonObject(body map[string]string) []byte {
	keys := slices.Sorted(maps.Keys(body))
	parts := make([]string, 0, len(keys))

	for _, key := range keys {
		parts = append(parts, strconv.Quote(key)+":"+strconv.Quote(body[key]))
	}

	return []byte("{" + strings.Join(parts, ",") + "}")
}

func authJSON(obs *observation, path string, body map[string]string) *request {
	return send(http.MethodPost, path, jsonObject(body), acceptJSON).
		withAccept(acceptJSON).withHeader("Origin", obs.side.base)
}

// authProbe sends req and keeps only what both sides must agree on.
func authProbe(obs *observation, label string, req *request) *probe {
	prb := obs.do(label, req)
	prb.Body = ""
	prb.BodyHash = ""

	// Better Auth's error codes are stable, unlike the rest of its bodies.
	var failed authError
	if prb.Status >= http.StatusBadRequest && json.Unmarshal(obs.raw[label], &failed) == nil {
		prb.Facts["code"] = failed.Code
	}

	return prb
}

// authError is Better Auth's error body.
type authError struct {
	Code string `json:"code"`
}

// cookieHeader turns Set-Cookie values into a Cookie request header.
func cookieHeader(setCookies []string) string {
	pairs := make([]string, 0, len(setCookies))

	for _, value := range setCookies {
		pair, _, _ := strings.Cut(value, ";")
		if name, val, ok := strings.Cut(pair, "="); ok && val != "" {
			pairs = append(pairs, strings.TrimSpace(name)+"="+val)
		}
	}

	return strings.Join(pairs, "; ")
}

func signUp(obs *observation, label, invite string) *probe {
	req := authJSON(obs, "/api/auth/sign-up/email", map[string]string{
		"email": dashboardEmail, "password": dashboardPass, "name": "Differential",
	})
	if invite != "" {
		req = req.withHeader(inviteHeader, invite)
	}

	return authProbe(obs, label, req)
}

// authSession is the part of /api/auth/get-session these scenarios read.
type authSession struct {
	User authUser `json:"user"`
}

type authUser struct {
	Email string `json:"email"`
}

func sessionEmail(obs *observation, label, cookie string) string {
	prb := authProbe(obs, label, get("/api/auth/get-session").withAccept(acceptJSON).withCookie(cookie))

	var session authSession

	if json.Unmarshal(obs.raw[label], &session) != nil || session.User.Email == "" {
		prb.Facts["signedIn"] = "false"

		return ""
	}

	prb.Facts["signedIn"] = "true"

	return session.User.Email
}

func dashboardAuth(obs *observation) error {
	obs.do("dashboard without a session", get(dashboardPath))
	obs.do("sign-in page", get(dashboardSignIn))

	signUp(obs, "sign-up, no invite", "")
	signUp(obs, "sign-up, wrong invite", "not-the-invite")

	created := signUp(obs, "sign-up, invite", localInvite)
	cookie := cookieHeader(created.cookies)
	obs.fact("sign-up set a session cookie", strconv.FormatBool(strings.Contains(cookie, "session_token=")))

	signUp(obs, "sign-up, same email again", localInvite)

	obs.fact("session email after sign-up", sessionEmail(obs, "session after sign-up", cookie))

	page := obs.do("dashboard with the session", get(dashboardPath).withCookie(cookie))
	obs.fact("dashboard shows the account",
		strconv.FormatBool(strings.Contains(page.Body, dashboardEmail) && strings.Contains(page.Body, "Will it run on Cloudflare?")))

	obs.do("sign-in page with the session", get(dashboardSignIn).withCookie(cookie))

	authProbe(obs, "sign-out", authJSON(obs, "/api/auth/sign-out", map[string]string{}).withCookie(cookie))
	obs.fact("session email after sign-out", sessionEmail(obs, "session after sign-out", cookie))

	again := authProbe(obs, "sign-in", authJSON(obs, "/api/auth/sign-in/email", map[string]string{
		"email": dashboardEmail, "password": dashboardPass,
	}))
	obs.fact("session email after sign-in", sessionEmail(obs, "session after sign-in", cookieHeader(again.cookies)))

	return nil
}

// dashboardSignInLimit fails sign-in until Better Auth's D1-backed limiter
// answers 429. Each scenario is its own client IP, so the bucket is fresh.
func dashboardSignInLimit(obs *observation) error {
	first := 0

	for attempt := range signInLimit + 2 {
		number := strconv.Itoa(attempt)

		prb := authProbe(obs, "wrong password "+number, authJSON(obs, "/api/auth/sign-in/email", map[string]string{
			"email": "nobody@example.test", "password": "wrong-password-" + number,
		}))
		if prb.Status == http.StatusTooManyRequests && first == 0 {
			first = attempt + 1
		}
	}

	obs.Probes = nil
	obs.fact("first 429 at attempt", strconv.Itoa(first))

	return nil
}
