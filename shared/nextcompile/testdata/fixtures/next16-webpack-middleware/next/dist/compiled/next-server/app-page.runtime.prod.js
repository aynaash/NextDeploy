// Test stand-in, NOT Next's file. The real 16.0.10 app-page runtime is
// ~500 kB; the webpack-built proxy only reads vendored["react-rsc"].React
// from it (and of React only the optional unstable_postpone), so this is all
// it needs.
"use strict";
module.exports = { vendored: { "react-rsc": { React: {} } } };
