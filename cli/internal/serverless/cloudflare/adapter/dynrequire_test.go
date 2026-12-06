package adapter

import (
	"strings"
	"testing"
)

func TestPatchDynamicRequires(t *testing.T) {
	tests := []struct {
		name string
		in   string
		want string
	}{
		{
			name: "static string literals untouched",
			in:   `const a = require("fs"); const b = require('node:path'); const c = require(` + "`crypto`" + `);`,
			want: `const a = require("fs"); const b = require('node:path'); const c = require(` + "`crypto`" + `);`,
		},
		{
			name: "strings and comments untouched",
			in: `const msg = "require(runtimeModule)";
const single = 'require(other)';
// require(commentedOut)
/* require(blockCommented) */
const tpl = ` + "`literal require(notCalled)`" + `;`,
			want: `const msg = "require(runtimeModule)";
const single = 'require(other)';
// require(commentedOut)
/* require(blockCommented) */
const tpl = ` + "`literal require(notCalled)`" + `;`,
		},
		{
			name: "dynamic identifier rewritten",
			in:   `const m = require(modPath);`,
			want: `const m = __ndDynRequire(modPath);`,
		},
		{
			name: "nested parentheses and multiline argument rewritten",
			in:   "const m = require(\n  resolveModule(name, options)\n);",
			want: "const m = __ndDynRequire(\n  resolveModule(name, options)\n);",
		},
		{
			name: "nested dynamic require inside dynamic require",
			in:   `const m = require(require(inner));`,
			want: `const m = __ndDynRequire(__ndDynRequire(inner));`,
		},
		{
			name: "function declaration and member call untouched alongside dynamic call",
			in:   `function require(id) { return id; } const x = obj.require(id); const y = require(id);`,
			want: `function require(id) { return id; } const x = obj.require(id); const y = __ndDynRequire(id);`,
		},
		{
			name: "shadowed function parameter require preserved, outer require rewritten",
			in:   `function execute(require) { return require(resolveSomething()); } const z = require(outerMod);`,
			want: `function execute(require) { return require(resolveSomething()); } const z = __ndDynRequire(outerMod);`,
		},
		{
			name: "shadowed arrow parameter require preserved",
			in:   `const f = (require) => { return require(path); }; const g = (require) => require(path); const h = require(realMod);`,
			want: `const f = (require) => { return require(path); }; const g = (require) => require(path); const h = __ndDynRequire(realMod);`,
		},
		{
			name: "shadowed const require preserved inside block only",
			in:   `{ const require = customLoader; require(a); } require(b);`,
			want: `{ const require = customLoader; require(a); } __ndDynRequire(b);`,
		},
		{
			name: "regex literal after control-flow parens preserved",
			in:   `if (condition) /require(dynamicPath)/.test(input); while (ok) /require(other)/.exec(s); const m = require(realMod);`,
			want: `if (condition) /require(dynamicPath)/.test(input); while (ok) /require(other)/.exec(s); const m = __ndDynRequire(realMod);`,
		},
		{
			name: "regex literal after statement block close preserved",
			in:   `if (a) { doWork(); } /require(dynamicPath)/.test(input);`,
			want: `if (a) { doWork(); } /require(dynamicPath)/.test(input);`,
		},
		{
			name: "regex literal with quote does not confuse scanner",
			in:   `const re = /"require(fake)"/g; const m = require(realMod);`,
			want: `const re = /"require(fake)"/g; const m = __ndDynRequire(realMod);`,
		},
		{
			name: "optional chained dynamic require rewritten",
			in:   `const m = require?.(specifier);`,
			want: `const m = __ndDynRequire(specifier);`,
		},
		{
			name: "template literal interpolation rewritten but literal text kept",
			in:   "const s = `require(nope) ${require(realMod)}`;",
			want: "const s = `require(nope) ${__ndDynRequire(realMod)}`;",
		},
		{
			name: "nested template interpolations rewritten",
			in:   "const s = `outer ${`inner ${require(deepMod)}`}`;",
			want: "const s = `outer ${`inner ${__ndDynRequire(deepMod)}`}`;",
		},
		{
			name: "dynamic concatenation rewritten",
			in:   `const m = require("./chunks/" + chunkName);`,
			want: `const m = __ndDynRequire("./chunks/" + chunkName);`,
		},
		{
			name: "dynamic template literal rewritten",
			in:   "const m = require(`./chunks/${name}`);",
			want: "const m = __ndDynRequire(`./chunks/${name}`);",
		},
		{
			name: "await dynamicImportEsmDefault rewritten in code only",
			in:   `const s = "await dynamicImportEsmDefault(x)"; const m = await dynamicImportEsmDefault(modPath);`,
			want: `const s = "await dynamicImportEsmDefault(x)"; const m = await __ndDynImport(modPath);`,
		},
	}

	for _, testCase := range tests {
		t.Run(testCase.name, func(t *testing.T) {
			got, err := patchDynamicRequires(testCase.in)
			if err != nil {
				t.Fatalf("unexpected error: %v", err)
			}

			if got != testCase.want {
				t.Errorf("patchDynamicRequires mismatch:\n--- got ---\n%s\n--- want ---\n%s", got, testCase.want)
			}
		})
	}
}

func TestPatchDynamicRequires_UnbalancedDelimitersError(t *testing.T) {
	cases := []struct {
		name string
		in   string
	}{
		{name: "unbalanced require paren", in: `const m = require(modPath`},
		{name: "unbalanced template interpolation", in: "const s = `${require(a)`"},
	}
	for _, testCase := range cases {
		t.Run(testCase.name, func(t *testing.T) {
			_, err := patchDynamicRequires(testCase.in)
			if err == nil {
				t.Fatalf("expected error for %s", testCase.name)
			}

			if !strings.Contains(err.Error(), "unbalanced") {
				t.Fatalf("expected unbalanced error, got: %v", err)
			}
		})
	}
}

func FuzzPatchDynamicRequires(f *testing.F) {
	f.Add(`require(path.resolve(a, b))`)
	f.Add(`const x = "require(foo)"`)
	f.Add(`if (x) /require(foo)/.test(y)`)
	f.Add(`function run(require) { return require(path); }`)
	f.Add("const s = `a ${require(b)} c`;")
	f.Add(`require?.(spec)`)
	f.Add(`require(unterminated`)

	f.Fuzz(func(t *testing.T, src string) {
		out, err := patchDynamicRequires(src)
		if err != nil {
			return
		}
		// Idempotence invariant: patching already-patched valid output must not
		// error and must produce identical output.
		out2, err2 := patchDynamicRequires(out)
		if err2 != nil {
			t.Fatalf("second pass errored on %q -> %q: %v", src, out, err2)
		}

		if out2 != out {
			t.Fatalf("not idempotent:\ninput: %q\npass1: %q\npass2: %q", src, out, out2)
		}
	})
}
