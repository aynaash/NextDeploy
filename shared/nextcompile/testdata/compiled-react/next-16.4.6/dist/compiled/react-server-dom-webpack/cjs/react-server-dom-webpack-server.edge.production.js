// Trimmed fixture: fragments of next@16.4.6 dist/compiled/react-server-dom-webpack/cjs/react-server-dom-webpack-server.edge.production.js (node_modules/next of an installed app), cut around the React
// version strings and the GHSA-xqc2 / GHSA-wx67 fix markers the CVE gate reads.
ached && chunk.buffer.detached)       throw Error(         "Cannot transport a detached buffer. This usually happens when trying to transport multiple buf
ix.length]) {       case "_":         prefix = backingStore.referencedEntries;         null === prefix && (prefix = backingStore.referencedEntries = []);         prefix.push([key, value]);         return;  
key$jscomp$0 = new FormData();         arrayRoot = response.referencedEntries;         if (null !== arrayRoot) {           for (value = r
,     backingStore = {       prefix: formFieldPrefix,       referencedEntries: null,       keyPointer: 0,       stringChunks: null,      
y) {     key.startsWith("$ACTION_")       ? key.startsWith("$ACTION_REF_")         ? (maybeActionKey = key)         : key.startsWith
beActionKey,     action = null;   if (actionKey.startsWith("$ACTION_REF_"))     (actionKey = "$ACTION_" + actionKey.slice(12) + ":")
rManifest, { id: body, bound: null }));   else throw Error("Cannot handle action key. This is a bug in React.");   return action.then(function (
   body.forEach(function (value, key) {     key.startsWith("$ACTION_REF_") && (actionKey = key);   });   if (null === actionKey) ret
