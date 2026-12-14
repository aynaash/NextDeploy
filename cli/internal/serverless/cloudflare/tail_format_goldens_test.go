package cloudflare

// tailFormatGoldens holds formatTailEvent output captured from the
// implementation before the lint refactor: [text, ndjson] per case.
func tailFormatGoldens() map[string][2]string {
	return map[string][2]string{
		"app crash simple": {
			"\x1b[38;5;246m{TIME}\x1b[0m \x1b[1m\x1b[38;5;214m[APP]\x1b[0m \x1b[1m\x1b[38;5;214mGET   \x1b[0m /docs/concepts/security?_rsc=abc \x1b[38;5;167m500\x1b[0m \x1b[38;5;246m(12.2ms)\x1b[0m\n       \x1b[38;5;246mCause:\x1b[0m  Route failed to load a Node-only module on Workers (externalRequire)\n       \x1b[38;5;107mHint:\x1b[0m   Check server imports on this route for Node-only deps (fs, gray-matter, child_process, native addons), bundle data at build time, or set compatibility_date >= 2025-09-15 (node:fs, node:os) in nextdeploy.yml: `nextdeploy doctor --fix` sets the tested date.\n       \x1b[38;5;246mDetail:\x1b[0m at Context.externalRequire [as x] (worker.mjs:3:12269)\n",
			"{\"ts\":\"2026-11-26T13:33:16.836Z\",\"requestId\":\"\",\"rayId\":\"\",\"method\":\"GET\",\"url\":\"https://nextdeploy.org/docs/concepts/security?_rsc=abc\",\"path\":\"/docs/concepts/security?_rsc=abc\",\"status\":500,\"outcome\":\"ok\",\"segmentPrefetch\":\"/_tree\",\"owner\":\"APP\",\"code\":\"app_external_require\",\"summary\":\"Route failed to load a Node-only module on Workers (externalRequire)\",\"hint\":\"Check server imports on this route for Node-only deps (fs, gray-matter, child_process, native addons), bundle data at build time, or set compatibility_date \\u003e= 2025-09-15 (node:fs, node:os) in nextdeploy.yml: `nextdeploy doctor --fix` sets the tested date.\",\"message\":\"at Context.externalRequire [as x] (worker.mjs:3:12269)\",\"wallTimeMs\":12.25,\"cpuTimeMs\":1.5}\n",
		},
		"app crash raw": {
			"\x1b[38;5;246m{TIME}\x1b[0m \x1b[1m\x1b[38;5;214m[APP]\x1b[0m \x1b[1m\x1b[38;5;214mGET   \x1b[0m /docs/concepts/security?_rsc=abc \x1b[38;5;167m500\x1b[0m \x1b[38;5;246m(12.2ms)\x1b[0m\n       \x1b[38;5;167m[error]\x1b[0m GET https://nextdeploy.org/docs/concepts/security?_rsc=abc\n       \x1b[38;5;167m[error]\x1b[0m ⨯     at Context.externalRequire [as x] (worker.mjs:3:12269)\n       \x1b[38;5;167m[error]\x1b[0m     at Context.externalRequire [as x] (worker.mjs:3:12269)\n",
			"{\"ts\":\"2026-11-26T13:33:16.836Z\",\"requestId\":\"\",\"rayId\":\"\",\"method\":\"GET\",\"url\":\"https://nextdeploy.org/docs/concepts/security?_rsc=abc\",\"path\":\"/docs/concepts/security?_rsc=abc\",\"status\":500,\"outcome\":\"ok\",\"segmentPrefetch\":\"/_tree\",\"owner\":\"APP\",\"code\":\"app_external_require\",\"summary\":\"Route failed to load a Node-only module on Workers (externalRequire)\",\"hint\":\"Check server imports on this route for Node-only deps (fs, gray-matter, child_process, native addons), bundle data at build time, or set compatibility_date \\u003e= 2025-09-15 (node:fs, node:os) in nextdeploy.yml: `nextdeploy doctor --fix` sets the tested date.\",\"message\":\"at Context.externalRequire [as x] (worker.mjs:3:12269)\",\"wallTimeMs\":12.25,\"cpuTimeMs\":1.5}\n",
		},
		"app crash owner filtered out": {
			"",
			"",
		},
		"app crash owner match": {
			"\x1b[38;5;246m{TIME}\x1b[0m \x1b[1m\x1b[38;5;214m[APP]\x1b[0m \x1b[1m\x1b[38;5;214mGET   \x1b[0m /docs/concepts/security?_rsc=abc \x1b[38;5;167m500\x1b[0m \x1b[38;5;246m(12.2ms)\x1b[0m\n       \x1b[38;5;246mCause:\x1b[0m  Route failed to load a Node-only module on Workers (externalRequire)\n       \x1b[38;5;107mHint:\x1b[0m   Check server imports on this route for Node-only deps (fs, gray-matter, child_process, native addons), bundle data at build time, or set compatibility_date >= 2025-09-15 (node:fs, node:os) in nextdeploy.yml: `nextdeploy doctor --fix` sets the tested date.\n       \x1b[38;5;246mDetail:\x1b[0m at Context.externalRequire [as x] (worker.mjs:3:12269)\n",
			"",
		},
		"ok with logs": {
			"\x1b[38;5;246m{TIME}\x1b[0m \x1b[1m\x1b[38;5;214mPOST  \x1b[0m /api/items \x1b[38;5;107m201\x1b[0m \x1b[38;5;246m(12.2ms)\x1b[0m\n       \x1b[37m[log]\x1b[0m created\n       \x1b[38;5;208m[warn]\x1b[0m slow 3 true\n       \x1b[37m[info]\x1b[0m \n",
			"{\"ts\":\"2026-11-26T13:33:16.836Z\",\"requestId\":\"\",\"rayId\":\"\",\"method\":\"POST\",\"url\":\"https://app.example/api/items\",\"path\":\"/api/items\",\"status\":201,\"outcome\":\"ok\",\"owner\":\"\",\"code\":\"\",\"summary\":\"\",\"hint\":\"\",\"message\":\"created\",\"wallTimeMs\":12.25,\"cpuTimeMs\":1.5}\n",
		},
		"ok errors only": {
			"",
			"",
		},
		"ok owner filter hides success": {
			"",
			"",
		},
		"route filter miss": {
			"",
			"",
		},
		"route filter hit": {
			"\x1b[38;5;246m{TIME}\x1b[0m \x1b[1m\x1b[38;5;214mPOST  \x1b[0m /api/items \x1b[38;5;107m201\x1b[0m \x1b[38;5;246m(12.2ms)\x1b[0m\n       \x1b[37m[log]\x1b[0m created\n       \x1b[38;5;208m[warn]\x1b[0m slow 3 true\n       \x1b[37m[info]\x1b[0m \n",
			"",
		},
		"not found": {
			"\x1b[38;5;246m{TIME}\x1b[0m \x1b[1m\x1b[38;5;214m[APP]\x1b[0m \x1b[1m\x1b[38;5;214mGET   \x1b[0m /missing \x1b[38;5;208m404\x1b[0m\n       \x1b[38;5;246mCause:\x1b[0m  Application returned HTTP 404\n       \x1b[38;5;107mHint:\x1b[0m   Check route matching, auth checks, or request validation in your app.\n",
			"{\"ts\":\"2026-11-26T13:33:16.836Z\",\"requestId\":\"\",\"rayId\":\"\",\"method\":\"GET\",\"url\":\"https://app.example/missing\",\"path\":\"/missing\",\"status\":404,\"outcome\":\"ok\",\"owner\":\"APP\",\"code\":\"app_http_4xx\",\"summary\":\"Application returned HTTP 404\",\"hint\":\"Check route matching, auth checks, or request validation in your app.\",\"message\":\"\",\"cpuTimeMs\":1.5}\n",
		},
		"cpu limit": {
			"\x1b[38;5;246m{TIME}\x1b[0m \x1b[1m\x1b[38;5;188m[PLATFORM]\x1b[0m \x1b[1m\x1b[38;5;214mGET   \x1b[0m /heavy \x1b[38;5;167m200\x1b[0m \x1b[38;5;246m(12.2ms)\x1b[0m \x1b[38;5;167m[exceededCpu]\x1b[0m\n       \x1b[38;5;246mCause:\x1b[0m  Worker exceeded Cloudflare CPU time limit\n       \x1b[38;5;107mHint:\x1b[0m   Optimize hot server paths or move heavy computation off the request path.\n       \x1b[38;5;246mDetail:\x1b[0m Error: Worker exceeded CPU time limit.\n",
			"{\"ts\":\"2026-11-26T13:33:16.836Z\",\"requestId\":\"\",\"rayId\":\"\",\"method\":\"GET\",\"url\":\"https://app.example/heavy\",\"path\":\"/heavy\",\"status\":200,\"outcome\":\"exceededCpu\",\"owner\":\"PLATFORM\",\"code\":\"platform_cpu_limit\",\"summary\":\"Worker exceeded Cloudflare CPU time limit\",\"hint\":\"Optimize hot server paths or move heavy computation off the request path.\",\"message\":\"Error: Worker exceeded CPU time limit.\",\"wallTimeMs\":12.25,\"cpuTimeMs\":1.5}\n",
		},
		"cpu limit raw": {
			"\x1b[38;5;246m{TIME}\x1b[0m \x1b[1m\x1b[38;5;188m[PLATFORM]\x1b[0m \x1b[1m\x1b[38;5;214mGET   \x1b[0m /heavy \x1b[38;5;167m200\x1b[0m \x1b[38;5;246m(12.2ms)\x1b[0m \x1b[38;5;167m[exceededCpu]\x1b[0m\n       \x1b[1m\x1b[38;5;167m[exception]\x1b[0m Error: Worker exceeded CPU time limit.\n",
			"",
		},
		"fatal log": {
			"\x1b[38;5;246m{TIME}\x1b[0m \x1b[38;5;246m[UNKNOWN]\x1b[0m \x1b[1m\x1b[38;5;214mGET   \x1b[0m /fatal \x1b[38;5;107m200\x1b[0m \x1b[38;5;246m(12.2ms)\x1b[0m\n       \x1b[38;5;246mCause:\x1b[0m  Unclassified server error\n       \x1b[38;5;107mHint:\x1b[0m   Run with --raw to inspect full logs, or add try/catch logging in your route.\n       \x1b[38;5;246mDetail:\x1b[0m boom\n",
			"",
		},
		"no request": {
			"\x1b[38;5;246m{TIME}\x1b[0m \x1b[1m\x1b[38;5;214mGET   \x1b[0m / \x1b[38;5;107m200\x1b[0m\n       \x1b[37m[log]\x1b[0m cron ran\n",
			"",
		},
		"unparsable url": {
			"\x1b[38;5;246m{TIME}\x1b[0m \x1b[1m\x1b[38;5;214mGET   \x1b[0m ::not a url \x1b[38;5;107m200\x1b[0m \x1b[38;5;246m(12.2ms)\x1b[0m\n",
			"",
		},
		"quiet asset": {
			"",
			"",
		},
		"quiet asset raw shows": {
			"\x1b[38;5;246m{TIME}\x1b[0m \x1b[1m\x1b[38;5;214mGET   \x1b[0m /_next/static/chunks/app.js \x1b[38;5;107m200\x1b[0m \x1b[38;5;246m(12.2ms)\x1b[0m\n",
			"",
		},
		"quiet favicon": {
			"",
			"",
		},
		"asset not quiet": {
			"\x1b[38;5;246m{TIME}\x1b[0m \x1b[1m\x1b[38;5;214mGET   \x1b[0m /_next/static/chunks/app.js \x1b[38;5;107m200\x1b[0m \x1b[38;5;246m(12.2ms)\x1b[0m\n",
			"",
		},
		"nil event": {
			"",
			"",
		},
	}
}
