import { NextResponse } from "next/server";
import { cookies } from "next/headers";

// One proxy, one behaviour per path: the fixture the legacy engine's
// middleware tests run against (shared/nextcompile/runtime_src/middleware_webpack.test.mjs).
export async function proxy(req) {
  const p = req.nextUrl.pathname;
  if (p === "/admin" || p.startsWith("/admin/")) {
    return new NextResponse("DENIED", { status: 401 });
  }
  if (p === "/mw/headers-cookies") {
    const c = await cookies();
    c.set("a", "1");
    c.set("b", "2", { httpOnly: true });
    return NextResponse.next();
  }
  if (p === "/mw/next-cookie") {
    const r = NextResponse.next();
    r.cookies.set("mw", "1");
    r.cookies.set("mw2", "2", { httpOnly: true, expires: new Date(0) });
    r.headers.set("x-from-mw", "yes");
    return r;
  }
  if (p === "/mw/redirect") {
    const r = NextResponse.redirect(new URL("/page", req.url));
    r.cookies.set("session", "SECRET", { httpOnly: true });
    r.cookies.set("theme", "dark");
    return r;
  }
  if (p === "/mw/json") {
    const r = NextResponse.json({ ok: false }, { status: 401 });
    r.cookies.set("t", "x", { httpOnly: true });
    return r;
  }
  if (p === "/mw/rewrite") {
    const r = NextResponse.rewrite(new URL("/other", req.url));
    r.cookies.set("rw", "1");
    return r;
  }
  if (p === "/mw/request-headers") {
    const headers = new Headers(req.headers);
    headers.set("x-injected", "from-proxy");
    return NextResponse.next({ request: { headers } });
  }
  if (p === "/mw/read-body") {
    const text = await req.text();
    return new NextResponse("middleware read " + text.length);
  }
  const r = NextResponse.next();
  r.headers.set("x-powered-by", "nextdeploy-webpack");
  return r;
}

export const config = { matcher: "/:path*" };
