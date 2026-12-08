// Trimmed fixture: fragments of next@16.5.0-canary.11 dist/compiled/react-server-dom-webpack/cjs/react-server-dom-webpack-server.edge.production.js (npm pack next@16.5.0-canary.11), cut around the React
// version strings and the GHSA-xqc2 / GHSA-wx67 fix markers the CVE gate reads.
y) {     key.startsWith("$ACTION_")       ? key.startsWith("$ACTION_REF_")         ? (maybeActionKey = key)         : key.startsWith
beActionKey,     action = null;   if (actionKey.startsWith("$ACTION_REF_"))     (actionKey = "$ACTION_" + actionKey.slice(12) + ":")
rManifest, { id: body, bound: null }));   else throw Error("Cannot handle action key. This is a bug in React.");   return action.then(function (
   body.forEach(function (value, key) {     key.startsWith("$ACTION_REF_") && (actionKey = key);   });   if (null === actionKey) ret
