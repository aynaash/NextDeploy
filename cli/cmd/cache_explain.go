package cmd

// Phase numbers of the `cache explain` walkthrough.
const (
	cachePhaseInit = iota + 1
	cachePhaseBuild
	cachePhaseRuntime
	cachePhaseReadiness
)

// cacheExplanation returns the `nextdeploy cache explain` text.
func cacheExplanation() *explanation {
	return &explanation{
		Name:     cacheCmdName,
		Synopsis: "Share the Next.js cache between VPS servers through Redis.",
		Summary: "On one server Next.js keeps ISR pages and fetch/unstable_cache data " +
			"in memory and on disk. On several servers each keeps its own copy, so " +
			"revalidatePath or revalidateTag on one server leaves the others serving " +
			"the old page until their own timer runs out. `cache init` sets " +
			"deployment.shared_cache: redis; the build then registers a Redis cache " +
			"handler in server.js, and every server reads, writes and revalidates the " +
			"same entries. Redis is yours to run, on a private network.",
		Phases:      cacheExplainPhases(),
		SubPipeline: nil,
		DataFlow:    "",
	}
}

func cacheExplainPhases() []phase {
	return []phase{
		{
			Num:   cachePhaseInit,
			Title: "cache init",
			Narrative: "Loads nextdeploy.yml (VPS targets only), adds `shared_cache: redis` " +
				"under deployment as one new line, checks the edited file loads with the " +
				"cache on, and swaps it in with a rename. An explicit shared_cache: none " +
				"is refused, not overridden. Prints the secrets and ship commands left to run.",
			Ref:      "cli/cmd/cache.go",
			Function: "cacheInit → setSharedCacheRedis",
			Input:    "nextdeploy.yml",
			Output:   "nextdeploy.yml with deployment.shared_cache: redis",
			Notes:    []string{"Running it again changes nothing."},
		},
		{
			Num:   cachePhaseBuild,
			Title: "Build: wire server.js",
			Narrative: "A standalone VPS build copies nextdeploy-cache-handler.cjs next to " +
				"server.js and adds one require line before Next loads. Without " +
				"shared_cache the line is removed again, so turning it off is a rebuild.",
			Ref:      "cli/internal/cachehandler/cachehandler.go",
			Function: "cachehandler.Wire / Unwire",
			Input:    ".next/standalone/server.js",
			Output:   "server.js + nextdeploy-cache-handler.cjs",
			Notes: []string{
				"Needs output: 'standalone'. A cacheHandler you set in next.config wins.",
			},
		},
		{
			Num:   cachePhaseRuntime,
			Title: "Runtime: one cache for every server",
			Narrative: "At start the handler reads NEXTDEPLOY_REDIS_URL. Entries are keyed by " +
				"app and build id; tags by app, so a revalidateTag on one server expires the " +
				"entry for all. A Redis that is down or slow (500 ms) is a cache miss, " +
				"never a failed request. A revalidate that cannot reach Redis is logged and " +
				"sent again with the next request that can. The same file registers a " +
				"\"use cache\" handler (Next's cacheHandlers: DefaultCache, RemoteCache) on " +
				"the same Redis and tags. Next 15 and 16.",
			Ref:      "cli/internal/cachehandler/nextdeploy-cache-handler.cjs",
			Function: "NextDeployCacheHandler",
			Input:    "NEXTDEPLOY_REDIS_URL (secret)",
			Output:   "",
			Notes:    []string{"Without the URL the server starts with its own cache and logs a warning."},
		},
		{
			Num:   cachePhaseReadiness,
			Title: "ship --all checks it",
			Narrative: "Before any server changes, `ship --all` refuses an app that revalidates " +
				"or uses \"use cache\" without a shared cache (CACHE_NOT_SHARED), a server missing the Redis URL " +
				"(REDIS_URL_MISSING), servers with different URLs (REDIS_URL_DIFFERS) or " +
				"different Server Actions keys (ACTIONS_KEY_DIFFERS), and a domain with no " +
				"DNS-01 provider (TLS_NEEDS_DNS01). Findings are in the `readiness` array of --json.",
			Ref:      "cli/internal/fleet/readiness.go",
			Function: "fleet.CheckReadiness",
			Input:    "",
			Output:   "",
			Notes:    nil,
		},
	}
}
