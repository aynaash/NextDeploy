// Strict lint for the JS runtimes embedded in the Go binary.
// Scope: shared/nextcompile/runtime_src (Cloudflare Worker) and
// internal/packaging/runtime (AWS Lambda bridge). Everything else is ignored
// here; frontend/ gets its own config later, evals/scenarios is never linted.
import js from "@eslint/js";
import globals from "globals";
import tseslint from "typescript-eslint";

const RUNTIME = "shared/nextcompile/runtime_src";
const BRIDGE = "internal/packaging/runtime";

export default tseslint.config(
  {
    // `npm run lint` passes only the two runtime folders. These ignores are a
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
);
