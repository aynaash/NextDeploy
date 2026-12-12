// proxy.ts: Next 16 Node-runtime middleware (runs at the edge on Workers).
//
// NextDeploy's generated edge guard already enforces auth + rate-limiting from
// nextdeploy.yml BEFORE this file runs, so keep app-specific logic here (e.g.
// request shaping, custom headers). Infra bindings (DB, R2, AI, secrets) are
// reachable via getEnv() from "@/lib/env".
import { NextResponse, type NextRequest } from "next/server";
import { labRoutesEnabled } from "@/lib/lab/flag";

const LAB_TARGET = "/lab/target";

function poweredBy(res: NextResponse): NextResponse {
  res.headers.set("x-powered-by", "nextdeploy-frontend");
  return res;
}

function labTarget(req: NextRequest, matched: string): URL {
  const url = req.nextUrl.clone();
  url.pathname = LAB_TARGET;
  url.search = "";
  url.searchParams.set("matched", matched);
  return url;
}

// /lab rules, one per kind of proxy behaviour NextDeploy must reproduce on
// Cloudflare. Each answers a fixed path so the differential test can call it.
function labRule(req: NextRequest): NextResponse {
  const path = req.nextUrl.pathname;

  switch (path) {
    case "/lab/redirect":
      return NextResponse.redirect(labTarget(req, "redirect"), 307);
    case "/lab/redirect-permanent":
      return NextResponse.redirect(labTarget(req, "redirect-permanent"), 308);
    case "/lab/rewrite":
      return NextResponse.rewrite(labTarget(req, "rewrite"));
    case "/lab/has-header":
      if (req.headers.get("x-lab-flag") === "on") return NextResponse.rewrite(labTarget(req, "header"));
      break;
    case "/lab/has-cookie":
      if (req.cookies.get("lab-flag")?.value === "on") return NextResponse.rewrite(labTarget(req, "cookie"));
      break;
    case "/lab/has-query":
      if (req.nextUrl.searchParams.get("flag") === "on") return NextResponse.rewrite(labTarget(req, "query"));
      break;
    case "/lab/missing-cookie":
      if (!req.cookies.has("lab-consent")) return NextResponse.redirect(labTarget(req, "missing-cookie"), 307);
      break;
    case "/lab/header": {
      const res = NextResponse.next();
      res.headers.set("x-lab-header", "one-path");
      return res;
    }
    case "/lab/request-header": {
      // A request header added here must reach the page.
      const headers = new Headers(req.headers);
      headers.set("x-lab-from-proxy", "set-by-proxy");
      return NextResponse.next({ request: { headers } });
    }
    default:
      break;
  }

  const res = NextResponse.next();
  res.headers.set("x-lab-proxy", "ran");
  return res;
}

export default function proxy(req: NextRequest) {
  if (req.nextUrl.pathname.startsWith("/lab/") && labRoutesEnabled()) {
    return poweredBy(labRule(req));
  }
  return poweredBy(NextResponse.next());
}

export const config = {
  // /lab/excluded is left out on purpose: the differential test checks that
  // a path the matcher excludes never runs the proxy.
  matcher: ["/((?!_next/static|_next/image|favicon.ico|lab/excluded).*)"],
};
