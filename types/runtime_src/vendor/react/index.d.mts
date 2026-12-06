// Typed surface of runtime_src/vendor/react/index.mjs, the standard-condition
// React build that VendorReact (shared/nextcompile/vendor.go) copies into each
// Worker bundle. For React 19 it is a CJS build behind a facade that does
// `export * from "./index.cjs"; export { default } from "./index.cjs";`, so
// the same members appear as named exports and on `default`.
//
// Only what runtime_src uses is declared (ssr.mjs: use + createElement).
// Checked against react@19.2.0 cjs/react.production.js
// (`exports.use = function (usable)`, `exports.createElement = function
// (type, config, children)`). The runtime still checks both members with
// typeof before use, because the vendored version is whatever the app installed.

/** A React element. Opaque to runtime_src: built here, consumed by react-dom. */
export interface ReactElement {
  readonly type: unknown;
  readonly props: unknown;
  readonly key: string | null;
}

/** A function component, as createElement accepts it. */
export type FunctionComponent = (props: Record<string, unknown>) => unknown;

/** Suspends the calling component until the thenable settles; returns its value. */
export function use<T>(usable: PromiseLike<T>): T;

export function createElement(
  type: string | FunctionComponent,
  props?: Record<string, unknown> | null,
  ...children: unknown[]
): ReactElement;

declare const React: {
  readonly use: typeof use;
  readonly createElement: typeof createElement;
};
export default React;
