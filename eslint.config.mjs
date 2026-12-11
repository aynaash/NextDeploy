// Strict lint for the JS runtimes embedded in the Go binary.
// Scope: shared/nextcompile/runtime_src (Cloudflare Worker),
// internal/packaging/runtime (AWS Lambda bridge) and cli/internal/cachehandler
// (the VPS shared-cache handler). Everything else is ignored
// here; frontend/ gets its own config later, evals/scenarios is never linted.
import js from "@eslint/js";
import globals from "globals";
import tseslint from "typescript-eslint";

const RUNTIME = "shared/nextcompile/runtime_src";
const BRIDGE = "internal/packaging/runtime";
const CACHE_HANDLER = "cli/internal/cachehandler";

export default tseslint.config(
  {
    // `npm run lint` passes only the runtime folders. These ignores are a
    // guard for a bare `eslint .`: never lint the eval apps or the frontend here.
    ignores: [`${RUNTIME}/vendor/**`, "evals/**", "frontend/**", "docs/**", "brag-output/**", "workspace/**", "**/node_modules/**"],
  },
  {
    linterOptions: { reportUnusedDisableDirectives: "error", reportUnusedInlineConfigs: "error" },
  },
  js.configs.recommended,
  ...tseslint.configs.strictTypeChecked,
  ...tseslint.configs.stylisticTypeChecked,
  {
    files: [`${RUNTIME}/**/*.mjs`],
    languageOptions: {
      sourceType: "module",
      // workerd: Web platform globals (fetch, Request, caches, streams…).
      // node:* builtins come in through explicit imports (nodejs_compat).
      globals: { ...globals.serviceworker, ...globals.es2023 },
      parserOptions: { project: "./tsconfig.runtime.json", tsconfigRootDir: import.meta.dirname },
    },
  },
  {
    files: [`${RUNTIME}/**/*.test.mjs`],
    languageOptions: { globals: { ...globals.node } },
  },
  {
    files: [`${BRIDGE}/**/*.js`],
    languageOptions: {
      sourceType: "commonjs",
      globals: { ...globals.node, ...globals.es2023 },
      parserOptions: { project: "./tsconfig.bridge.json", tsconfigRootDir: import.meta.dirname },
    },
    rules: {
      // bridge.js is CommonJS by design: Lambda loads it as the handler next to
      // the CJS Next standalone server.js. require() is the module system here,
      // not a style choice; tsc still types every require() call.
      "@typescript-eslint/no-require-imports": "off",
    },
  },
  {
    files: [`${CACHE_HANDLER}/**/*.cjs`],
    languageOptions: {
      sourceType: "commonjs",
      globals: { ...globals.node, ...globals.es2023 },
      parserOptions: { project: "./tsconfig.cachehandler.json", tsconfigRootDir: import.meta.dirname },
    },
    rules: {
      // The handler is CommonJS on purpose: the wiring line require()s it from
      // server.js, which is CommonJS or ESM-with-createRequire depending on
      // the app, and a .cjs file loads the same way in both.
      "@typescript-eslint/no-require-imports": "off",
    },
  },
  {
    files: [`${CACHE_HANDLER}/**/*.mjs`],
    languageOptions: {
      sourceType: "module",
      globals: { ...globals.node, ...globals.es2023 },
      parserOptions: { project: "./tsconfig.cachehandler.json", tsconfigRootDir: import.meta.dirname },
    },
  },
);
