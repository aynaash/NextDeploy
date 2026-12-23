import Link from "next/link";
import { CodeBlock } from "@/components/copy-button";
import DocPrevNext from "@/components/doc-prev-next";
import GitHubStarButton from "@/components/github-star-button";
import { docCategories } from "@/lib/docs-config";
import { Tabs, TabsContent, TabsList, TabsTrigger } from "@/components/ui/tabs";
import {
  AlertTriangle,
  Check,
  Cloud,
  FileText,
  Lock,
  Play,
  Server,
  Share2,
  Shield,
  Terminal,
} from "lucide-react";
import type { Metadata } from "next";

function VideoPlaceholder({
  title,
  badge = "Video",
}: {
  title: string;
  badge?: string;
}) {
  return (
    <div className="w-full bg-surface-900/40 border border-surface-800 rounded-xl p-8 flex flex-col items-center justify-center text-center mb-8">
      <div className="w-12 h-12 rounded-full bg-surface-800 border border-surface-700 flex items-center justify-center mb-3">
        <Play className="w-5 h-5 text-surface-300 ml-0.5" />
      </div>
      <p className="text-white font-medium text-sm">
        {title}
      </p>
      <div className="text-surface-500 text-xs mt-1 font-mono">{badge}</div>
    </div>
  );
}

function YouTubeEmbed({ id, title }: { id: string; title: string }) {
  return (
    <div className="aspect-video w-full mb-8 rounded-xl overflow-hidden border border-surface-800 bg-surface-900/50">
      <iframe
        width="100%"
        height="100%"
        src={`https://www.youtube.com/embed/${id}`}
        title={title}
        allow="accelerometer; autoplay; clipboard-write; encrypted-media; gyroscope; picture-in-picture; web-share"
        allowFullScreen
        className="w-full h-full"
      ></iframe>
    </div>
  );
}

export const metadata: Metadata = {
  title: "Docs",
  description:
    "How to deploy a Next.js app with NextDeploy to your own Linux VPS, AWS Lambda, or Cloudflare Workers.",
  alternates: {
    canonical: "/docs",
  },
  openGraph: {
    title: "NextDeploy docs",
    description:
      "How to deploy a Next.js app with NextDeploy to your own Linux VPS, AWS Lambda, or Cloudflare Workers.",
    url: "/docs",
    type: "website",
    siteName: "NextDeploy",
    locale: "en_US",
    images: [
      {
        url: "/og.png",
        width: 1200,
        height: 630,
        alt: "NextDeploy docs",
      },
    ],
  },
  twitter: {
    card: "summary_large_image",
    title: "NextDeploy docs",
    description:
      "How to deploy a Next.js app with NextDeploy to your own Linux VPS, AWS Lambda, or Cloudflare Workers.",
    images: ["/og.png"],
  },
};

export default function DocsIndex() {
  return (
    <div className="py-6 sm:py-12 prose prose-invert max-w-5xl mx-auto">
      {/* ─── HEADER ─── */}
      <div className="flex flex-wrap items-center justify-between gap-4 mb-6">
        <h1 className="text-2xl sm:text-3xl md:text-4xl font-bold text-white m-0">
          NextDeploy docs
        </h1>
        <GitHubStarButton />
      </div>

      <p className="text-muted-300 text-base sm:text-lg mb-4">
        NextDeploy deploys Next.js apps to servers you own. When you build, it
        reads your Next.js output and writes down what it finds: routes,
        integrations, secrets and assets. Then it uses that to deploy to your
        own VPS, AWS Lambda, or Cloudflare Workers, with no platform in the
        middle.
      </p>
      <p className="text-muted-400 text-sm mb-8">
        There&apos;s no monthly platform bill. Your app runs on your own server
        or in your own cloud account.
      </p>

      <div className="bg-surface-900/60 border border-surface-800 rounded-lg p-4 mb-6 flex items-start gap-3">
        <span className="inline-flex items-center px-2 py-0.5 rounded text-xs font-mono font-medium bg-brand-500/10 text-brand-400 border border-brand-500/20 shrink-0 mt-0.5">
          v1.2
        </span>
        <div className="text-sm text-surface-300 leading-relaxed">
          Ready for production with Next.js 14, 15 and 16.4+ (Turbopack and webpack) on a Linux VPS, AWS Lambda and Cloudflare Workers. Run{" "}
          <code className="text-surface-200 bg-surface-800/80 px-1.5 py-0.5 rounded font-mono text-xs">nextdeploy update</code> to get the
          latest binary.
        </div>
      </div>

      {/* ─── DAY-ONE NEXT.JS COMPATIBILITY CALLOUT ─── */}
      <div className="bg-gradient-to-br from-brand-500/15 via-surface-900/90 to-surface-900/70 border-2 border-brand-500/40 rounded-2xl p-6 sm:p-7 mb-10 shadow-lg shadow-brand-500/5">
        <h2 className="text-xl sm:text-2xl font-bold text-white mt-0 mb-3">
          New Next.js releases work on day one
        </h2>
        <p className="text-sm sm:text-base text-surface-200 leading-relaxed mb-4">
          OpenNext gets Next.js onto Cloudflare Workers by wrapping the webpack
          build output. That breaks whenever Next.js changes its internals, like
          the React vendoring in Next.js 16.4. NextDeploy doesn&apos;t use that
          layer at all. It takes the Turbopack standalone output as it is and
          bundles its own Worker with a Go adapter.
        </p>
        <div className="grid grid-cols-1 sm:grid-cols-3 gap-2.5 mb-4">
          <div className="px-3 py-2 rounded-lg bg-surface-950/80 border border-surface-800 flex items-center gap-2 text-xs sm:text-sm text-white font-medium">
            <Check className="w-4 h-4 text-brand-400 shrink-0" />
            <span>No JS shim to break</span>
          </div>
          <div className="px-3 py-2 rounded-lg bg-surface-950/80 border border-surface-800 flex items-center gap-2 text-xs sm:text-sm text-white font-medium">
            <Check className="w-4 h-4 text-brand-400 shrink-0" />
            <span>No webpack</span>
          </div>
          <div className="px-3 py-2 rounded-lg bg-surface-950/80 border border-surface-800 flex items-center gap-2 text-xs sm:text-sm text-white font-medium">
            <Check className="w-4 h-4 text-brand-400 shrink-0" />
            <span>No React version conflicts</span>
          </div>
        </div>
        <p className="text-xs sm:text-sm text-surface-300 m-0">
          <Link
            href="/docs/advanced/nextjs-16-turbopack-on-cloudflare"
            className="text-brand-400 hover:text-brand-300 font-medium underline decoration-dotted underline-offset-2"
          >
            How the Turbopack build and the Go adapter work
          </Link>
        </p>
      </div>

      <hr className="border-surface-800 my-8 sm:my-10" />

      {/* ─── HOW IT ACTUALLY WORKS ─── */}
      <h2 className="text-2xl sm:text-3xl font-bold text-white mb-4">
        How it works
      </h2>
      <p className="text-muted-300 mb-6">
        Most deploy tools just move your build from A to B. NextDeploy reads it
        first. Every{" "}
        <code className="text-brand-400 bg-surface-900 px-1.5 py-0.5 rounded">
          nextdeploy build
        </code>{" "}
        writes a{" "}
        <code className="text-brand-400 bg-surface-900 px-1.5 py-0.5 rounded">
          metadata.json
        </code>{" "}
        that describes your Next.js output before a single file is uploaded:
      </p>

      <div className="grid md:grid-cols-2 lg:grid-cols-3 gap-4 mb-8">
        {[
          {
            title: "Route classification",
            desc: "Sorts routes into static, SSR, ISR, API and middleware by parsing the Next.js manifests into one metadata.json file. You don't have to configure anything.",
            accent: "text-brand-400",
            border: "hover:border-brand-500/30",
          },
          {
            title: "Integration detection",
            desc: "Finds Stripe, Cloudinary, Google Analytics, YouTube and other external origins by reading the build output, not your source code.",
            accent: "text-info-400",
            border: "hover:border-info-500/30",
          },
          {
            title: "ISR awareness",
            desc: "Records which routes use ISR and how often they revalidate. This is the groundwork for clearing only the CDN paths that changed instead of the whole cache.",
            accent: "text-code-400",
            border: "hover:border-code-500/30",
          },
          {
            title: "Secret cross-referencing",
            desc: "Knows which integrations your app uses, so it can warn you before a deploy if it found Stripe but STRIPE_KEY is missing.",
            accent: "text-warning-400",
            border: "hover:border-warning-500/30",
          },
          {
            title: "Git provenance",
            desc: "Records the commit hash and whether the tree was dirty at build time, in the build lock file, so you can trace every deploy. Warns you if you're shipping uncommitted changes.",
            accent: "text-danger-400",
            border: "hover:border-danger-500/30",
          },
          {
            title: "Sandboxing",
            desc: "Runs your app under systemd as an unprivileged nextdeploy user, with ProtectSystem=strict and PrivateTmp, so the process can reach as little as possible.",
            accent: "text-warning-500",
            border: "hover:border-warning-500/30",
          },
          {
            title: "WAF and HMAC",
            desc: "On a VPS, Caddy runs the Coraza WAF with the OWASP Core Rule Set, and every request from the CLI to the daemon is signed with HMAC-SHA256.",
            accent: "text-code-400",
            border: "hover:border-code-500/30",
          },
          {
            title: "Agent Trace",
            desc: "Saves what your AI coding agent (Antigravity, Claude Code, Cursor) was working on, the prompts it saw and the diffs it made. You can read it in a local UI on :4044 and take over with one command.",
            accent: "text-brand-400",
            border: "hover:border-brand-500/30",
          },
          {
            title: "Build fingerprint",
            desc: "Records your package manager, entrypoint, output mode, Next.js version and every asset, so it deploys exactly what your app needs.",
            accent: "text-muted-300",
            border: "hover:border-surface-600",
          },
        ].map(({ title, desc, accent, border }) => (
          <div
            key={title}
            className={`p-5 bg-surface-900/30 border border-surface-800 rounded-xl ${border} transition-colors`}
          >
            <h4 className={`${accent} font-semibold text-sm mb-2`}>{title}</h4>
            <p className="text-muted-400 text-sm leading-relaxed m-0">{desc}</p>
          </div>
        ))}
      </div>

      <div className="bg-surface-900/50 border border-surface-700 rounded-xl p-5 mb-8">
        <p className="text-muted-300 text-sm leading-relaxed m-0">
          This is what makes NextDeploy more than a deploy script. The metadata
          drives the checks before a deploy, targeted cache invalidation and
          deploy provenance. Later, and this is still on the roadmap, it will
          also set up CloudFront behaviors per route, so requests that
          don&apos;t need Lambda never reach it.
        </p>
      </div>

      <hr className="border-surface-800 my-8 sm:my-10" />

      {/* ─── WHAT IT HANDLES TODAY ─── */}
      <h2 className="text-2xl sm:text-3xl font-bold text-white mb-6">
        What works today
      </h2>
      <div className="grid md:grid-cols-2 gap-4 mb-8 text-muted-300">
        <ul className="space-y-3 list-none p-0 m-0">
          <li className="flex gap-3 items-start">
            <Check className="w-4 h-4 text-brand-400 shrink-0 mt-1" />
            <span>
              <strong>VPS deploys</strong>: a health-checked port swap with no
              downtime, Caddy as the reverse proxy, Fail2Ban and HSTS
            </span>
          </li>
          <li className="flex gap-3 items-start">
            <Check className="w-4 h-4 text-brand-400 shrink-0 mt-1" />
            <span>
              <strong>Process isolation</strong>: an unprivileged
              nextdeploy user, ProtectSystem=strict, PrivateTmp and NoNewPrivileges
            </span>
          </li>
          <li className="flex gap-3 items-start">
            <Check className="w-4 h-4 text-brand-400 shrink-0 mt-1" />
            <span>
              <strong>AWS serverless</strong>: Lambda, S3, CloudFront and ACM,
              all set up on your first deploy
            </span>
          </li>
          <li className="flex gap-3 items-start">
            <Check className="w-4 h-4 text-brand-400 shrink-0 mt-1" />
            <span>
              <strong>Build analysis</strong>: reads every Next.js build,
              classifies routes and detects integrations
            </span>
          </li>
          <li className="flex gap-3 items-start">
            <Check className="w-4 h-4 text-brand-400 shrink-0 mt-1" />
            <span>
              <strong>Lambda bridge adapter</strong>: turns Lambda events into
              HTTP requests for the Next.js standalone server
            </span>
          </li>
        </ul>
        <ul className="space-y-3 list-none p-0 m-0">
          <li className="flex gap-3 items-start">
            <Check className="w-4 h-4 text-brand-400 shrink-0 mt-1" />
            <span>
              <strong>Secrets</strong>: encrypted locally, pushed to AWS
              Secrets Manager, and loaded by a Lambda extension at cold start
            </span>
          </li>
          <li className="flex gap-3 items-start">
            <Check className="w-4 h-4 text-brand-400 shrink-0 mt-1" />
            <span>
              <strong>Audit log</strong>: a structured JSON log of every
              command and system change
            </span>
          </li>
          <li className="flex gap-3 items-start">
            <Check className="w-4 h-4 text-brand-400 shrink-0 mt-1" />
            <span>
              <strong>Rollbacks</strong>: a VPS keeps the last 5 releases, and
              serverless restores from deploy history in S3
            </span>
          </li>
          <li className="flex gap-3 items-start">
            <Check className="w-4 h-4 text-brand-400 shrink-0 mt-1" />
            <span>
              <strong>Deploy provenance</strong>: git commit, dirty state,
              Next.js version and build time on every deploy
            </span>
          </li>
          <li className="flex gap-3 items-start">
            <Check className="w-4 h-4 text-brand-400 shrink-0 mt-1" />
            <span>
              <strong>Self-updating CLI</strong>: one static binary with no
              runtime dependencies, updated from GitHub Releases
            </span>
          </li>
        </ul>
      </div>

      <div className="bg-surface-900/40 border border-surface-800 rounded-xl p-6 mb-8">
        <h4 className="text-white font-semibold mb-3 flex items-center gap-2 text-base">
          <AlertTriangle className="w-4 h-4 text-warning-400 shrink-0" /> Limits
          to know about
        </h4>
        <ul className="space-y-2 text-sm text-surface-400 list-disc pl-5 m-0">
          <li>
            <strong className="text-surface-200 font-medium">AWS Lambda size limit:</strong>{" "}
            Lambda packages can&apos;t be bigger than 250MB unzipped. Run <code className="text-xs bg-surface-800 px-1 py-0.5 rounded text-surface-200">nextdeploy inspect</code> to see which dependencies are heavy before you ship.
          </li>
          <li>
            <strong className="text-surface-200 font-medium">AWS runs in one region:</strong>{" "}
            Lambda deploys to a single region (<code className="text-xs bg-surface-800 px-1 py-0.5 rounded text-surface-200">us-east-1</code> for CloudFront + ACM). If you need compute that runs close to users everywhere without cold starts, use the Cloudflare Workers target.
          </li>
          <li>
            <strong className="text-surface-200 font-medium">Selective CDN invalidation:</strong>{" "}
            Full invalidation and incremental cache updates work today. Invalidating only the routes that changed, based on ISR metadata, is on the roadmap and being worked on.
          </li>
          <li>
            <strong className="text-surface-200 font-medium">Targets:</strong>{" "}
            Linux VPS (Caddy + Go sidecar), Cloudflare Workers (NextServer engine) and AWS (Lambda + S3 + CloudFront) are running in production. GCP Cloud Run and Azure are planned.
          </li>
        </ul>
      </div>

      <hr className="border-surface-800 my-8 sm:my-10" />

      {/* ─── REQUIREMENTS ─── */}
      <h2 className="text-2xl sm:text-3xl font-bold text-white mb-4">
        What you need before you deploy
      </h2>
      <p className="text-muted-300 mb-4">
        You need a Next.js 14, 15 or 16 app (
        <code className="text-brand-400 bg-surface-900 px-1.5 py-0.5 rounded">
          output: &apos;standalone&apos;
        </code>{" "}
        is recommended), plus a few things for your target. For a full-stack app on a Linux VPS, that means:
      </p>
      <div className="bg-surface-900/40 border border-surface-800 rounded-xl p-6 mb-6">
        <ul className="space-y-2.5 text-sm text-surface-300 list-none p-0 m-0">
          <li className="flex items-start gap-2.5">
            <Check className="w-4 h-4 text-brand-400 shrink-0 mt-0.5" />
            <span>
              <strong className="text-white">A Linux VPS:</strong> an Ubuntu or Debian server with a public IPv4 address and ports <code className="text-xs bg-surface-800 px-1 py-0.5 rounded text-surface-200">22</code>, <code className="text-xs bg-surface-800 px-1 py-0.5 rounded text-surface-200">80</code> and <code className="text-xs bg-surface-800 px-1 py-0.5 rounded text-surface-200">443</code> open.
            </span>
          </li>
          <li className="flex items-start gap-2.5">
            <Check className="w-4 h-4 text-brand-400 shrink-0 mt-0.5" />
            <span>
              <strong className="text-white">A non-root <code className="text-xs bg-surface-800 px-1 py-0.5 rounded text-surface-200">sudo</code> user:</strong> an SSH user that isn&apos;t root, for example <code className="text-xs bg-surface-800 px-1 py-0.5 rounded text-surface-200">deploy</code> or <code className="text-xs bg-surface-800 px-1 py-0.5 rounded text-surface-200">ubuntu</code>. <code className="text-xs bg-surface-800 px-1 py-0.5 rounded text-surface-200">nextdeploy prepare</code> refuses <code className="text-xs bg-surface-800 px-1 py-0.5 rounded text-surface-200">root</code> by default.
            </span>
          </li>
          <li className="flex items-start gap-2.5">
            <Check className="w-4 h-4 text-brand-400 shrink-0 mt-0.5" />
            <span>
              <strong className="text-white">The path to your SSH key:</strong> set your local key (<code className="text-xs bg-surface-800 px-1 py-0.5 rounded text-surface-200">key_path: ~/.ssh/id_ed25519</code>) in <code className="text-xs bg-surface-800 px-1 py-0.5 rounded text-surface-200">nextdeploy.yml</code> so the CLI can connect over SSH and SFTP.
            </span>
          </li>
          <li className="flex items-start gap-2.5">
            <Check className="w-4 h-4 text-brand-400 shrink-0 mt-0.5" />
            <span>
              <strong className="text-white">DNS for your domain:</strong> an <code className="text-xs bg-surface-800 px-1 py-0.5 rounded text-surface-200">A</code> record pointing your domain at the VPS IP, so Caddy can get a Let&apos;s Encrypt certificate.
            </span>
          </li>
          <li className="flex items-start gap-2.5">
            <Check className="w-4 h-4 text-brand-400 shrink-0 mt-0.5" />
            <span>
              <strong className="text-white">Your secrets (Doppler is recommended, or use a <code className="text-xs bg-surface-800 px-1 py-0.5 rounded text-surface-200">.env</code> file):</strong> sync runtime variables with <code className="text-xs bg-surface-800 px-1 py-0.5 rounded text-surface-200">doppler run -- nextdeploy secrets sync</code> or <code className="text-xs bg-surface-800 px-1 py-0.5 rounded text-surface-200">nextdeploy secrets load .env.production</code>.
            </span>
          </li>
        </ul>
        <p className="text-xs text-surface-400 mt-4 mb-0">
          Deploying to AWS or Cloudflare Workers? The{" "}
          <Link href="/docs/getting-started/requirements" className="text-brand-400 hover:text-brand-300">
            requirements guide
          </Link>{" "}
          covers those too.
        </p>
      </div>

      <hr className="border-surface-800 my-8 sm:my-10" />

      {/* ─── INSTALLATION ─── */}
      <h2 className="text-2xl sm:text-3xl font-bold text-white mb-6">Installation</h2>

      <h3 className="text-lg sm:text-xl font-semibold text-white mt-8 mb-3">
        CLI (your machine)
      </h3>
      <p className="text-muted-300 mb-4">
        One static binary. You don&apos;t need Node or anything else installed.
      </p>
      <Tabs defaultValue="linux" className="w-full mb-8">
        <TabsList className="bg-surface-900 border border-surface-700">
          <TabsTrigger value="linux">Linux / macOS</TabsTrigger>
          <TabsTrigger value="windows">Windows</TabsTrigger>
          <TabsTrigger value="go">Go (source)</TabsTrigger>
        </TabsList>
        <TabsContent value="linux" className="mt-2">
          <CodeBlock code="curl -sSf https://nextdeploy.org/install.sh | sh" />
        </TabsContent>
        <TabsContent value="windows" className="mt-2">
          <CodeBlock
            code={`curl.exe -sSfO https://nextdeploy.org/install.bat && install.bat`}
          />
        </TabsContent>
        <TabsContent value="go" className="mt-2">
          <CodeBlock code="go install github.com/aynaash/nextdeploy/v3/cli@latest" />
        </TabsContent>
      </Tabs>

      <h3 className="text-lg sm:text-xl font-semibold text-white mt-8 mb-3">
        Daemon (VPS only)
      </h3>
      <p className="text-muted-300 mb-4">
        Runs as a systemd service on your server. It handles health checks,
        atomic swaps, releases and secret injection, and the CLI talks to it
        over a Unix socket. You don&apos;t install it by hand.{" "}
        <em>You don&apos;t need it for serverless.</em>
      </p>
      <Tabs defaultValue="prepare" className="w-full mb-8">
        <TabsList className="bg-surface-900 border border-surface-700">
          <TabsTrigger value="prepare">nextdeploy prepare</TabsTrigger>
          <TabsTrigger value="go">Go (source)</TabsTrigger>
        </TabsList>
        <TabsContent value="prepare" className="mt-2">
          <CodeBlock code="nextdeploy prepare" />
          <p className="text-xs text-surface-400 mt-2 mb-0">
            Run it from your machine. It sets up the server and installs nextdeployd.
          </p>
        </TabsContent>
        <TabsContent value="go" className="mt-2">
          <CodeBlock code="go install github.com/aynaash/nextdeploy/v3/daemon/cmd/nextdeployd@main" />
        </TabsContent>
      </Tabs>

      <hr className="border-surface-800 my-8 sm:my-10" />

      {/* ─── VPS DEPLOYMENT ─── */}
      <h2 className="text-2xl sm:text-3xl font-bold text-white mb-2">Deploy to a VPS</h2>
      <p className="text-muted-400 mb-6 text-sm">
        Any Linux server you own or rent.
      </p>

      <h3 className="text-lg sm:text-xl font-semibold text-white mt-8 mb-3">
        1. Initialize
      </h3>
      <CodeBlock code="nextdeploy init" className="mb-4" />
      <p className="text-muted-300 mb-6">
        Creates{" "}
        <code className="bg-surface-900 px-2 py-1 rounded text-brand-400 font-mono">
          nextdeploy.yml
        </code>{" "}
        in your project root, with defaults filled in.
      </p>

      <h3 className="text-lg sm:text-xl font-semibold text-white mt-8 mb-3">
        2. Configure
      </h3>
      <CodeBlock
        code={`version: "1.0"
target_type: vps

app:
  name: my-next-app
  domain: app.example.com
  port: 3000
  environment: production

servers:
  - name: prod
    host: 1.2.3.4
    port: 22
    username: deploy
    key_path: ~/.ssh/id_ed25519`}
        className="mb-8"
      />
      <p className="text-muted-400 text-xs mb-8 -mt-4">
        Use a non-root user with <code className="text-brand-400">sudo</code> (for example <code className="text-brand-400">deploy</code> or <code className="text-brand-400">ubuntu</code>) and point <code className="text-brand-400">key_path</code> at your local SSH private key. Sync your runtime secrets with <code className="text-brand-400">doppler run -- nextdeploy secrets sync</code> (recommended) or <code className="text-brand-400">nextdeploy secrets load .env.production</code>.
      </p>

      <YouTubeEmbed
        id="9C8WNZSS5o0"
        title="NextDeploy VPS tutorial: deploying without downtime"
      />

      <h3 className="text-lg sm:text-xl font-semibold text-white mt-8 mb-3">
        3. Prepare the server (once)
      </h3>
      <p className="text-muted-300 mb-4">
        Sets up the server with nothing pre-installed on it (no Ansible or
        Python): it installs Node, Bun, Caddy, Fail2Ban and the NextDeploy daemon. It sets up systemd with isolation turned on (
        <code className="text-brand-400">User=nextdeploy</code>,{" "}
        <code className="text-brand-300">ProtectSystem=strict</code>), the Unix
        socket permissions, and HTTPS in Caddy.
      </p>
      <CodeBlock code="nextdeploy prepare" className="mb-8" />

      <h3 className="text-lg sm:text-xl font-semibold text-white mt-8 mb-3">
        4. Deploy
      </h3>
      <CodeBlock code="nextdeploy ship" className="mb-4" />
      <p className="text-muted-300 mb-4">
        <code className="text-brand-400 bg-surface-900 px-1.5 py-0.5 rounded">
          ship
        </code>{" "}
        does the whole thing in one step. It reads your Next.js output, writes
        the metadata and the artifact, uploads them over SFTP, and tells the
        daemon to swap ports. The new release has to pass a health check before
        any traffic moves to it. If nothing changed since the last build, it
        skips the build.
      </p>
      <p className="text-muted-400 text-sm mb-8">
        If your CI pipeline has a separate build stage, run{" "}
        <code className="text-brand-400 bg-surface-900 px-1.5 py-0.5 rounded">
          nextdeploy build
        </code>{" "}
        there. It produces the same artifact{" "}
        <code className="text-brand-400 bg-surface-900 px-1.5 py-0.5 rounded">
          ship
        </code>{" "}
        would have built. Add{" "}
        <code className="text-brand-400 bg-surface-900 px-1.5 py-0.5 rounded">
          --force
        </code>{" "}
        to either command to skip the incremental cache.
      </p>

      <h3 className="text-lg sm:text-xl font-semibold text-white mt-8 mb-3">Rollback</h3>
      <p className="text-muted-300 mb-4">
        The daemon keeps your last 5 releases. To go back to the previous one:
      </p>
      <CodeBlock code="nextdeploy rollback" className="mb-8" />

      <hr className="border-surface-800 my-8 sm:my-10" />

      {/* ─── SERVERLESS DEPLOYMENT ─── */}
      <h2 className="text-2xl sm:text-3xl font-bold text-white mb-2">
        Deploy to AWS (serverless)
      </h2>
      <p className="text-muted-400 mb-6 text-sm">
        No servers and no daemon. NextDeploy sets up Lambda, S3 and CloudFront
        for you.
      </p>

      <div className="bg-info-500/10 border border-info-500/20 rounded-lg p-4 mb-8">
        <h4 className="text-info-400 font-semibold mb-1">
          What gets created on your first deploy
        </h4>
        <ul className="text-info-200/80 text-sm space-y-1 list-disc pl-5 m-0 mt-2">
          <li>
            An S3 bucket with the right MIME types and cache headers for each
            asset type
          </li>
          <li>A Lambda function and its IAM execution role</li>
          <li>
            A Lambda Function URL behind CloudFront OAC, so Lambda is never
            public
          </li>
          <li>An ACM certificate for your custom domain</li>
          <li>A CloudFront distribution connected to both S3 and Lambda</li>
          <li>An AWS Secrets Manager namespace for your app</li>
        </ul>
        <p className="text-info-200/70 text-xs mt-3">
          <em>
            You need AWS credentials in <code>~/.aws/credentials</code>{" "}
            with the permissions listed in the AWS deployer permissions
            section.
          </em>
        </p>
      </div>

      <h3 className="text-lg sm:text-xl font-semibold text-white mt-8 mb-3">
        1. Configure
      </h3>
      <CodeBlock
        code={`version: "1.0"
target_type: serverless

app:
  name: my-next-app
  domain: app.example.com

serverless:
  provider: aws
  region: us-east-1      # ACM certificates must be us-east-1 for CloudFront`}
        className="mb-8"
      />

      <VideoPlaceholder
        title="Video: deploying to AWS"
        badge="Coming soon"
      />

      <h3 className="text-lg sm:text-xl font-semibold text-white mt-8 mb-3">
        2. Add <code className="text-brand-400">output: &apos;standalone&apos;</code>
      </h3>
      <CodeBlock
        code={`// next.config.mjs
const nextConfig = {
  output: 'standalone',
}
export default nextConfig`}
        className="mb-4"
      />
      <div className="bg-surface-900/50 border border-surface-700 rounded-xl p-5 mb-8">
        <h4 className="text-white font-semibold mb-2">Why standalone?</h4>
        <p className="text-muted-400 text-sm leading-relaxed m-0">
          A default Next.js build includes all of <code>node_modules</code>,
          often more than 500MB, which is over Lambda&apos;s 250MB unzipped
          limit. Standalone mode traces the imports you actually use and
          produces a self-contained <code>server.js</code>. NextDeploy then
          adds a bridge adapter that turns Lambda invocation events into HTTP
          requests the Next.js server understands.
        </p>
      </div>

      <h3 className="text-lg sm:text-xl font-semibold text-white mt-8 mb-3">
        3. Deploy
      </h3>
      <CodeBlock code="nextdeploy ship" className="mb-4" />
      <p className="text-muted-300 mb-6">
        One command does the whole thing.{" "}
        <code className="bg-surface-900 px-2 py-1 rounded text-brand-400 font-mono">
          ship
        </code>{" "}
        builds your app (only if something changed), then:
      </p>

      <div className="grid md:grid-cols-2 gap-4 mb-8">
        {[
          {
            step: "1",
            title: "Check the build",
            desc: "Reads metadata.json (route types, integrations, ISR config, git state) and checks it before uploading anything.",
          },
          {
            step: "2",
            title: "Push secrets",
            desc: "Syncs secrets to AWS Secrets Manager. They never go into the artifact or straight into Lambda env vars.",
          },
          {
            step: "3",
            title: "Upload static assets",
            desc: "Syncs public/ and _next/static/ to S3 with the right MIME type and cache headers for each asset type.",
          },
          {
            step: "4",
            title: "Deploy Lambda",
            desc: "Adds the bridge adapter, zips .next/standalone/ and updates Lambda with UpdateFunctionCode, retrying while IAM changes propagate.",
          },
          {
            step: "5",
            title: "SSL and DNS",
            desc: "Requests an ACM certificate and writes a DNS guide into the report. Run ship again once DNS has propagated.",
          },
          {
            step: "6",
            title: "Clear the CDN cache",
            desc: "Triggers a CloudFront /* invalidation. Invalidating only the routes that changed, using ISR metadata, is on the roadmap.",
          },
        ].map(({ step, title, desc }) => (
          <div
            key={step}
            className="flex gap-4 p-4 bg-surface-900/30 border border-surface-800 rounded-xl"
          >
            <span className="shrink-0 w-8 h-8 rounded-full bg-brand-500/20 border border-brand-500/40 flex items-center justify-center text-brand-400 font-bold text-sm">
              {step}
            </span>
            <div>
              <h4 className="text-white font-semibold text-sm mb-1">{title}</h4>
              <p className="text-muted-400 text-sm leading-relaxed">{desc}</p>
            </div>
          </div>
        ))}
      </div>

      <hr className="border-surface-800 my-8 sm:my-10" />

      {/* ─── SECRETS ─── */}
      <h2 className="text-2xl sm:text-3xl font-bold text-white mb-2">Secrets</h2>
      <p className="text-muted-400 mb-2 text-sm">
        Secrets are encrypted on your machine. They never go into build
        artifacts and never get hardcoded into Lambda env vars.
      </p>
      <p className="text-muted-500 mb-6 text-xs italic">
        The CLI also signs every command it sends to the daemon with
        HMAC-SHA256, so the daemon can tell the command really came from you.
      </p>

      <CodeBlock
        code={`nextdeploy secrets set DATABASE_URL "postgres://user:pass@host/db"
nextdeploy secrets load
nextdeploy secrets list
nextdeploy secrets unset OLD_KEY`}
        className="mb-8"
      />

      <div className="bg-surface-900/50 border border-surface-700 rounded-xl p-6 mb-8">
        <h4 className="text-white font-semibold mb-3 flex items-center gap-2">
          <Lock className="w-4 h-4 text-code-400" /> Where secrets are stored
        </h4>
        <ul className="space-y-3 text-sm text-muted-400 list-none p-0 m-0">
          <li className="flex gap-4 items-start">
            <span className="text-muted-500 shrink-0 w-16">VPS</span>
            <span>
              Encrypted on disk at{" "}
              <code className="text-brand-400">/opt/nextdeploy/secrets/</code>{" "}
              with 0600 permissions. They&apos;re decrypted and passed to your
              app as environment variables when it starts. The key is derived
              per machine.
            </span>
          </li>
          <li className="flex gap-4 items-start">
            <span className="text-muted-500 shrink-0 w-16">AWS</span>
            <span>
              Pushed to AWS Secrets Manager under{" "}
              <code className="text-brand-400">
                nextdeploy/apps/&lt;name&gt;/production
              </code>
              . Lambda fetches them at cold start through the AWS Secrets
              Extension, and your code reads them from{" "}
              <code className="text-brand-400">process.env</code> as usual.
              Lambda only gets the ARN, never the values.
            </span>
          </li>
        </ul>
      </div>

      <hr className="border-surface-800 my-8 sm:my-10" />

      {/* ─── DNS CONFIGURATION ─── */}
      <h2 className="text-2xl sm:text-3xl font-bold text-white mb-2">DNS</h2>
      <p className="text-muted-400 mb-6 text-sm">
        How to point your domain at what you just deployed.
      </p>

      <div className="bg-brand-500/10 border border-brand-500/20 rounded-lg p-5 mb-8">
        <h4 className="text-brand-400 font-semibold mb-2 flex items-center gap-2">
          <Share2 className="w-4 h-4" /> The DNS guide
        </h4>
        <p className="text-brand-200/70 text-sm leading-relaxed m-0">
          NextDeploy writes a{" "}
          <code className="text-brand-300 bg-surface-900 px-1.5 py-0.5 rounded">
            dns.md
          </code>{" "}
          file to your project root and adds a DNS setup guide to your deploy
          report. It tells you exactly which records to add at your registrar.
        </p>
      </div>

      <div className="grid md:grid-cols-2 gap-8 mb-8">
        <div>
          <h3 className="text-lg sm:text-xl font-semibold text-white mb-3 flex items-center gap-2">
            <Server className="w-5 h-5 text-info-400" /> VPS
          </h3>
          <p className="text-muted-400 text-sm mb-4">
            Point your domain straight at your server&apos;s IP.
          </p>
          <ul className="space-y-2 text-sm text-muted-300 list-disc pl-5">
            <li>
              <strong className="text-white">A record:</strong>{" "}
              <code className="text-info-400">@</code> &rarr;{" "}
              <code className="text-info-400">Server IP</code>
            </li>
            <li>
              <strong className="text-white">CNAME:</strong>{" "}
              <code className="text-info-400">www</code> &rarr;{" "}
              <code className="text-info-400">@</code>
            </li>
          </ul>
          <p className="text-muted-500 text-xs mt-4 italic">
            Once DNS propagates, Caddy gets a Let&apos;s Encrypt certificate on
            its own.
          </p>
        </div>

        <div>
          <h3 className="text-lg sm:text-xl font-semibold text-white mb-3 flex items-center gap-2">
            <Cloud className="w-5 h-5 text-code-400" /> Serverless (AWS)
          </h3>
          <p className="text-muted-400 text-sm mb-4">
            This takes two steps: prove you own the domain, then send traffic
            to it.
          </p>
          <ul className="space-y-4 text-sm text-muted-300 list-none p-0">
            <li>
              <strong className="text-white block mb-1">
                1. SSL validation (ACM)
              </strong>
              <span className="text-xs text-muted-500">
                Add the CNAME records from your report so AWS can check that
                you own the domain.
              </span>
            </li>
            <li>
              <strong className="text-white block mb-1">
                2. Traffic routing
              </strong>
              <span className="text-xs text-muted-500">
                Point your domain at the CloudFront distribution:
              </span>
              <div className="mt-1">
                <code className="text-code-400">@</code> &rarr;{" "}
                <code className="text-code-400">xxxx.cloudfront.net</code>
              </div>
            </li>
          </ul>
        </div>
      </div>

      <hr className="border-surface-800 my-8 sm:my-10" />

      {/* ─── SECURITY & ISOLATION ─── */}
      <h2 className="text-2xl sm:text-3xl font-bold text-white mb-2">
        Security and isolation
      </h2>
      <p className="text-muted-400 mb-6 text-sm">
        Locked down by default, on a VPS and on serverless.
      </p>

      <div className="grid md:grid-cols-2 gap-6 mb-8">
        {[
          {
            icon: <Lock className="w-5 h-5 text-code-400" />,
            title: "Signed daemon commands",
            desc: "Every command from the CLI to the daemon has to carry a valid HMAC-SHA256 signature. The shared secret is created during 'nextdeploy prepare', so only your CLI can control your apps.",
          },
          {
            icon: <Shield className="w-5 h-5 text-brand-400" />,
            title: "Coraza WAF",
            desc: "Caddy runs a web application firewall with the OWASP Core Rule Set. By default it detects SQL injection, XSS and common exploit attempts and logs them. Set waf.mode: block and it stops them before they reach your app.",
          },
          {
            icon: <Server className="w-5 h-5 text-info-400" />,
            title: "Systemd sandboxing",
            desc: "Apps run as the unprivileged nextdeploy user with ProtectSystem=strict and PrivateTmp=yes. The process sees as little of the kernel as possible and can't write outside its release directory.",
          },
          {
            icon: <FileText className="w-5 h-5 text-warning-400" />,
            title: "Audit log",
            desc: "Every deploy, secret change and system command is written as JSON to /var/log/nextdeployd/audit.log, so you can always see what changed on the server.",
          },
          {
            icon: <Lock className="w-5 h-5 text-info-500" />,
            title: "Mutual TLS (mTLS)",
            desc: "If you want to manage the daemon over the network, it can also listen on TCP with mTLS. Both the client and the server then have to present valid certificates.",
          },
          {
            icon: <Shield className="w-5 h-5 text-danger-500" />,
            title: "Socket permissions",
            desc: "The Unix socket belongs to the 'nextdeploy' group with 0660 permissions, which keeps other users on the server away from the deploy controls.",
          },
        ].map(({ icon, title, desc }) => (
          <div
            key={title}
            className="p-5 bg-surface-900/30 border border-surface-800 rounded-xl hover:border-surface-700 transition-colors"
          >
            <div className="flex items-center gap-3 mb-3">
              {icon}
              <h4 className="text-white font-semibold m-0">{title}</h4>
            </div>
            <p className="text-muted-400 text-sm leading-relaxed m-0">{desc}</p>
          </div>
        ))}
      </div>

      <hr className="border-surface-800 my-8 sm:my-10" />

      {/* ─── NEXTCORE METADATA ─── */}
      <h2 className="text-2xl sm:text-3xl font-bold text-white mb-2">
        NextCore metadata
      </h2>
      <p className="text-muted-400 mb-6 text-sm">
        This is what lets one app deploy to any of the providers.
      </p>

      <p className="text-muted-300 mb-6">
        During <code className="text-brand-400">nextdeploy build</code>, the
        NextCore engine reads through your Next.js build output. It doesn&apos;t
        just copy files. It works out what each route and asset is for.
      </p>

      <div className="bg-surface-900/50 border border-surface-700 rounded-xl p-6 mb-8">
        <h4 className="text-white font-semibold mb-4">
          What it looks at
        </h4>
        <div className="grid sm:grid-cols-2 gap-4 text-xs">
          <div className="p-3 bg-surface-900/80 border border-surface-800 rounded-lg">
            <div className="text-brand-400 font-bold mb-1">
              Manifests
            </div>
            <div className="text-muted-400">
              Parses .next/routes-manifest.json to map every route (static,
              dynamic, ISR, middleware).
            </div>
          </div>
          <div className="p-3 bg-surface-900/80 border border-surface-800 rounded-lg">
            <div className="text-info-400 font-bold mb-1">
              Integrations
            </div>
            <div className="text-muted-400">
              Finds Stripe, Cloudinary and others by scanning chunks for calls
              to external origins.
            </div>
          </div>
          <div className="p-3 bg-surface-900/80 border border-surface-800 rounded-lg">
            <div className="text-code-400 font-bold mb-1">
              Secrets
            </div>
            <div className="text-muted-400">
              Checks the integrations it found against your stored secrets and
              warns you about missing ones.
            </div>
          </div>
          <div className="p-3 bg-surface-900/80 border border-surface-800 rounded-lg">
            <div className="text-warning-400 font-bold mb-1">Git provenance</div>
            <div className="text-muted-400">
              Records the commit hash, branch and dirty state, so you can trace
              every deploy.
            </div>
          </div>
        </div>
      </div>

      <p className="text-muted-300 mb-6">
        The resulting{" "}
        <code className="text-brand-400 font-mono">metadata.json</code> is the
        source of truth for every provider:
      </p>

      <div className="grid md:grid-cols-2 gap-8 mb-8">
        <div className="p-5 bg-info-500/5 border border-info-500/10 rounded-xl">
          <h4 className="text-info-400 font-semibold mb-3 flex items-center gap-2">
            <Server className="w-4 h-4" /> VPS (nextdeployd)
          </h4>
          <ul className="space-y-2 text-sm text-muted-400 list-disc pl-5">
            <li>Maps the entrypoint to a sandboxed systemd service</li>
            <li>Picks a port for the release and remembers it</li>
            <li>Turns the domain settings into Caddyfile directives</li>
          </ul>
        </div>
        <div className="p-5 bg-code-500/5 border border-code-500/10 rounded-xl">
          <h4 className="text-code-400 font-semibold mb-3 flex items-center gap-2">
            <Cloud className="w-4 h-4" /> AWS serverless
          </h4>
          <ul className="space-y-2 text-sm text-muted-400 list-disc pl-5">
            <li>Splits assets between S3 (static) and Lambda (dynamic)</li>
            <li>Sets up CloudFront behaviors for each route type</li>
            <li>Maps secrets to AWS Secrets Manager</li>
          </ul>
        </div>
      </div>

      <hr className="border-surface-800 my-8 sm:my-10" />

      {/* ─── CLI REFERENCE ─── */}
      <h2 className="text-2xl sm:text-3xl font-bold text-white mb-6">CLI reference</h2>
      <div className="space-y-3 mb-8">
        {[
          {
            cmd: "nextdeploy init",
            desc: "Creates nextdeploy.yml in your project",
          },
          {
            cmd: "nextdeploy ship",
            desc: "Builds (only if something changed) and deploys in one step. This is the command you'll use most. It deploys to a VPS or serverless depending on nextdeploy.yml.",
          },
          {
            cmd: "nextdeploy ship --force",
            desc: "Does a full rebuild before deploying, skipping the incremental cache.",
          },
          {
            cmd: "nextdeploy build",
            desc: "Runs only the build: reads the Next.js output, classifies routes, detects integrations, and writes metadata.json and app.tar.gz. Useful in CI when build and deploy run on different runners.",
          },
          {
            cmd: "nextdeploy build --force",
            desc: "Rebuilds from scratch.",
          },
          {
            cmd: "nextdeploy prepare",
            desc: "Sets up a VPS with Caddy, the daemon, Fail2Ban, Node, Bun and systemd (VPS only)",
          },
          {
            cmd: "nextdeploy rollback",
            desc: "Goes back to the previous release (from the VPS release buffer or the S3 history)",
          },
          {
            cmd: "nextdeploy status",
            desc: "Shows health, the active release, a route summary and resource usage",
          },
          {
            cmd: "nextdeploy logs",
            desc: "Streams your app's logs from the server",
          },
          {
            cmd: "nextdeploy secrets load",
            desc: "Loads secrets from a .env file onto your server",
          },
          {
            cmd: "nextdeploy secrets set KEY VALUE",
            desc: "Encrypts a secret and stores it in the daemon's store or AWS Secrets Manager, depending on your target",
          },
          {
            cmd: "nextdeploy secrets list",
            desc: "Lists secret names. Values are never shown.",
          },
          {
            cmd: "nextdeploy secrets unset KEY",
            desc: "Deletes one or more secrets for good",
          },
          {
            cmd: "nextdeploy update",
            desc: "Updates the CLI binary from GitHub Releases",
          },
        ].map(({ cmd, desc }) => (
          <div
            key={cmd}
            className="flex flex-col sm:flex-row sm:items-center gap-2 sm:gap-6 p-4 bg-surface-900/30 border border-surface-800 rounded-xl"
          >
            <code className="text-brand-400 font-mono text-xs sm:text-sm shrink-0 break-all sm:break-normal sm:whitespace-nowrap">
              {cmd}
            </code>
            <span className="text-muted-400 text-sm">{desc}</span>
          </div>
        ))}
      </div>

      <hr className="border-surface-800 my-8 sm:my-10" />

      {/* ─── CONFIG REFERENCE ─── */}
      <h2 className="text-2xl sm:text-3xl font-bold text-white mb-6">
        Config reference
      </h2>
      <Tabs defaultValue="vps" className="w-full mb-8">
        <TabsList className="bg-surface-900 border border-surface-700">
          <TabsTrigger value="vps">VPS</TabsTrigger>
          <TabsTrigger value="serverless">Serverless</TabsTrigger>
        </TabsList>
        <TabsContent value="vps" className="mt-2">
          <CodeBlock
            code={`version: "1.0"
target_type: vps

app:
  name: my-next-app         # Used for process naming and secret namespacing
  domain: app.example.com   # Caddy configures HTTPS automatically
  port: 3000
  environment: production

servers:
  - name: prod
    host: 1.2.3.4
    port: 22
    username: deploy
    key_path: ~/.ssh/id_rsa

secrets:
  provider: local           # "local" | "doppler" coming soon

logging:
  enabled: true`}
          />
        </TabsContent>
        <TabsContent value="serverless" className="mt-2">
          <CodeBlock
            code={`version: "1.0"
target_type: serverless

app:
  name: my-next-app
  domain: app.example.com

serverless:
  provider: aws             # "cloudflare" | "gcp" | "azure" coming soon
  region: us-east-1         # Must be us-east-1 for CloudFront + ACM
  # Optional: NextDeploy provisions these automatically on first ship:
  s3_bucket: my-nextjs-assets
  cloudfront_id: EXXXXXXXXXXXXXXXXX
  lambda_function_name: my-next-app-handler`}
          />
        </TabsContent>
      </Tabs>

      <hr className="border-surface-800 my-8 sm:my-10" />

      {/* ─── ARCHITECTURE ─── */}
      <h2 className="text-2xl sm:text-3xl font-bold text-white mb-6">Architecture</h2>

      <h3 className="text-lg sm:text-xl font-semibold text-white mt-8 mb-4">VPS</h3>
      <div className="my-6 p-3 sm:p-6 bg-surface-900/50 border border-surface-800 rounded-2xl flex flex-col items-center overflow-x-auto">
        <svg viewBox="0 0 860 390" className="w-full max-w-4xl min-w-[640px]">
          <defs>
            <marker
              id="vps-arrow-brand"
              markerWidth="8"
              markerHeight="6"
              refX="7"
              refY="3"
              orientation="auto"
            >
              <polygon points="0 0, 8 3, 0 6" fill="var(--color-brand-500)" />
            </marker>
            <marker
              id="vps-arrow-muted"
              markerWidth="8"
              markerHeight="6"
              refX="7"
              refY="3"
              orientation="auto"
            >
              <polygon points="0 0, 8 3, 0 6" fill="var(--color-surface-400)" />
            </marker>
            <marker
              id="vps-arrow-code"
              markerWidth="8"
              markerHeight="6"
              refX="7"
              refY="3"
              orientation="auto"
            >
              <polygon points="0 0, 8 3, 0 6" fill="var(--color-code-400)" />
            </marker>
            <marker
              id="vps-arrow-accent"
              markerWidth="8"
              markerHeight="6"
              refX="7"
              refY="3"
              orientation="auto"
            >
              <polygon points="0 0, 8 3, 0 6" fill="var(--color-accent-400)" />
            </marker>
          </defs>

          {/* Local / Client Boundary */}
          <rect
            x="18"
            y="24"
            width="184"
            height="342"
            rx="12"
            fill="none"
            stroke="var(--color-surface-700)"
            strokeWidth="1.5"
            strokeDasharray="4 4"
          />
          <text
            x="110"
            y="46"
            textAnchor="middle"
            fill="var(--color-surface-400)"
            fontSize="11"
            fontWeight="600"
          >
            Clients &amp; local CLI
          </text>

          <rect
            x="34"
            y="70"
            width="152"
            height="62"
            rx="8"
            fill="var(--color-surface-800)"
            stroke="var(--color-info-500)"
            strokeWidth="2"
          />
          <text
            x="110"
            y="97"
            textAnchor="middle"
            fill="var(--color-surface-100)"
            fontSize="13"
            fontWeight="600"
          >
            Users / browser
          </text>
          <text x="110" y="115" textAnchor="middle" fill="var(--color-surface-400)" fontSize="10">
            HTTPS :443
          </text>

          <rect
            x="34"
            y="278"
            width="152"
            height="62"
            rx="8"
            fill="var(--color-brand-900)"
            stroke="var(--color-brand-500)"
            strokeWidth="2"
          />
          <text
            x="110"
            y="305"
            textAnchor="middle"
            fill="var(--color-brand-50)"
            fontSize="13"
            fontWeight="600"
          >
            nextdeploy CLI
          </text>
          <text x="110" y="323" textAnchor="middle" fill="var(--color-brand-200)" fontSize="10">
            ship / rollback / prepare
          </text>

          {/* Production VPS Boundary */}
          <rect
            x="275"
            y="24"
            width="565"
            height="342"
            rx="12"
            fill="none"
            stroke="var(--color-surface-700)"
            strokeWidth="1.5"
            strokeDasharray="4 4"
          />
          <text
            x="557"
            y="46"
            textAnchor="middle"
            fill="var(--color-surface-400)"
            fontSize="11"
            fontWeight="600"
          >
            Production Linux VPS
          </text>

          <rect
            x="305"
            y="70"
            width="170"
            height="62"
            rx="8"
            fill="var(--color-surface-800)"
            stroke="var(--color-code-500)"
            strokeWidth="2"
          />
          <text
            x="390"
            y="97"
            textAnchor="middle"
            fill="var(--color-surface-100)"
            fontSize="13"
            fontWeight="600"
          >
            Caddy + Coraza WAF
          </text>
          <text x="390" y="115" textAnchor="middle" fill="var(--color-surface-400)" fontSize="10">
            Auto-TLS &amp; OWASP CRS
          </text>

          <rect
            x="305"
            y="278"
            width="170"
            height="62"
            rx="8"
            fill="var(--color-surface-800)"
            stroke="var(--color-info-500)"
            strokeWidth="2"
          />
          <text
            x="390"
            y="305"
            textAnchor="middle"
            fill="var(--color-surface-100)"
            fontSize="13"
            fontWeight="600"
          >
            nextdeployd daemon
          </text>
          <text x="390" y="323" textAnchor="middle" fill="var(--color-surface-400)" fontSize="10">
            HMAC-SHA256 &amp; audit log
          </text>

          <rect
            x="590"
            y="56"
            width="220"
            height="52"
            rx="8"
            fill="var(--color-surface-800)"
            stroke="var(--color-brand-500)"
            strokeWidth="2"
          />
          <text
            x="700"
            y="79"
            textAnchor="middle"
            fill="var(--color-surface-100)"
            fontSize="12"
            fontWeight="600"
          >
            shared_static/ &amp; public/
          </text>
          <text x="700" y="96" textAnchor="middle" fill="var(--color-surface-400)" fontSize="10">
            Cumulative chunks (NVMe sendfile)
          </text>

          <rect
            x="590"
            y="126"
            width="220"
            height="52"
            rx="8"
            fill="var(--color-surface-800)"
            stroke="var(--color-danger-500)"
            strokeWidth="2"
          />
          <text
            x="700"
            y="149"
            textAnchor="middle"
            fill="var(--color-surface-100)"
            fontSize="12"
            fontWeight="600"
          >
            Fail2Ban (caddy-waf)
          </text>
          <text x="700" y="166" textAnchor="middle" fill="var(--color-surface-400)" fontSize="10">
            Bans IPs from WAF audit.log
          </text>

          <rect
            x="590"
            y="196"
            width="220"
            height="56"
            rx="8"
            fill="var(--color-surface-800)"
            stroke="var(--color-accent-400)"
            strokeWidth="2"
            strokeDasharray="4 3"
          />
          <text
            x="700"
            y="220"
            textAnchor="middle"
            fill="var(--color-accent-300)"
            fontSize="12"
            fontWeight="600"
          >
            Go sidecar (optional)
          </text>
          <text x="700" y="237" textAnchor="middle" fill="var(--color-surface-400)" fontSize="10">
            HTML/RSC cache &amp; /_next/image
          </text>

          <rect
            x="590"
            y="284"
            width="220"
            height="62"
            rx="8"
            fill="var(--color-surface-800)"
            stroke="var(--color-warning-500)"
            strokeWidth="2"
          />
          <text
            x="700"
            y="311"
            textAnchor="middle"
            fill="var(--color-surface-100)"
            fontSize="13"
            fontWeight="600"
          >
            Next.js release
          </text>
          <text x="700" y="329" textAnchor="middle" fill="var(--color-surface-400)" fontSize="10">
            127.0.0.1:&lt;port&gt; (systemd)
          </text>

          {/* Edges */}
          <path
            d="M 186 101 L 303 101"
            fill="none"
            stroke="var(--color-code-400)"
            strokeWidth="2"
            markerEnd="url(#vps-arrow-code)"
          />
          <text x="238" y="91" textAnchor="middle" fill="var(--color-code-400)" fontSize="10" fontWeight="600">
            HTTPS :443
          </text>

          <path
            d="M 186 309 L 303 309"
            fill="none"
            stroke="var(--color-brand-500)"
            strokeWidth="2"
            markerEnd="url(#vps-arrow-brand)"
          />
          <text x="238" y="299" textAnchor="middle" fill="var(--color-brand-400)" fontSize="10" fontWeight="600">
            SSH / SFTP
          </text>

          <path
            d="M 390 278 L 390 134"
            fill="none"
            stroke="var(--color-surface-400)"
            strokeWidth="1.5"
            strokeDasharray="3 3"
            markerEnd="url(#vps-arrow-muted)"
          />
          <text x="398" y="208" textAnchor="start" fill="var(--color-surface-400)" fontSize="10">
            Validate &amp; reload
          </text>

          <path
            d="M 475 82 L 588 82"
            fill="none"
            stroke="var(--color-brand-500)"
            strokeWidth="1.5"
            markerEnd="url(#vps-arrow-brand)"
          />
          <text x="532" y="72" textAnchor="middle" fill="var(--color-brand-400)" fontSize="10">
            /_next/static/*
          </text>

          <path
            d="M 475 100 L 542 100 L 542 152 L 588 152"
            fill="none"
            stroke="var(--color-surface-400)"
            strokeWidth="1.5"
            strokeDasharray="3 3"
            markerEnd="url(#vps-arrow-muted)"
          />
          <text x="564" y="143" textAnchor="middle" fill="var(--color-surface-400)" fontSize="10">
            audit.log
          </text>

          <path
            d="M 475 114 L 522 114 L 522 224 L 588 224"
            fill="none"
            stroke="var(--color-accent-400)"
            strokeWidth="1.5"
            markerEnd="url(#vps-arrow-accent)"
          />
          <text x="554" y="214" textAnchor="middle" fill="var(--color-accent-300)" fontSize="10">
            lb_policy first
          </text>

          <path
            d="M 700 252 L 700 282"
            fill="none"
            stroke="var(--color-accent-400)"
            strokeWidth="1.5"
            markerEnd="url(#vps-arrow-accent)"
          />
          <text x="710" y="271" textAnchor="start" fill="var(--color-accent-300)" fontSize="10">
            SSR / API
          </text>

          <path
            d="M 475 126 L 500 126 L 500 300 L 588 300"
            fill="none"
            stroke="var(--color-code-400)"
            strokeWidth="1.5"
            strokeDasharray="3 3"
            markerEnd="url(#vps-arrow-code)"
          />
          <text x="544" y="291" textAnchor="middle" fill="var(--color-code-400)" fontSize="10">
            Direct / fallback
          </text>

          <path
            d="M 475 322 L 588 322"
            fill="none"
            stroke="var(--color-surface-400)"
            strokeWidth="1.5"
            strokeDasharray="3 3"
            markerEnd="url(#vps-arrow-muted)"
          />
          <text x="532" y="340" textAnchor="middle" fill="var(--color-surface-400)" fontSize="10">
            Probe + systemd
          </text>
        </svg>
      </div>

      <h3 className="text-lg sm:text-xl font-semibold text-white mt-8 mb-4">Serverless (AWS)</h3>
      <div className="my-6 p-3 sm:p-6 bg-surface-900/50 border border-surface-800 rounded-2xl flex flex-col items-center overflow-x-auto">
        <svg viewBox="0 0 860 320" className="w-full max-w-4xl min-w-[640px]">
          <defs>
            <marker
              id="aws-arrow-brand"
              markerWidth="8"
              markerHeight="6"
              refX="7"
              refY="3"
              orientation="auto"
            >
              <polygon points="0 0, 8 3, 0 6" fill="var(--color-brand-500)" />
            </marker>
            <marker
              id="aws-arrow-muted"
              markerWidth="8"
              markerHeight="6"
              refX="7"
              refY="3"
              orientation="auto"
            >
              <polygon points="0 0, 8 3, 0 6" fill="var(--color-surface-400)" />
            </marker>
            <marker
              id="aws-arrow-code"
              markerWidth="8"
              markerHeight="6"
              refX="7"
              refY="3"
              orientation="auto"
            >
              <polygon points="0 0, 8 3, 0 6" fill="var(--color-code-400)" />
            </marker>
          </defs>

          <rect
            x="18"
            y="24"
            width="184"
            height="272"
            rx="12"
            fill="none"
            stroke="var(--color-surface-700)"
            strokeWidth="1.5"
            strokeDasharray="4 4"
          />
          <text
            x="110"
            y="46"
            textAnchor="middle"
            fill="var(--color-surface-400)"
            fontSize="11"
            fontWeight="600"
          >
            Clients &amp; local CLI
          </text>

          <rect
            x="34"
            y="64"
            width="152"
            height="60"
            rx="8"
            fill="var(--color-surface-800)"
            stroke="var(--color-info-500)"
            strokeWidth="2"
          />
          <text
            x="110"
            y="91"
            textAnchor="middle"
            fill="var(--color-surface-100)"
            fontSize="13"
            fontWeight="600"
          >
            Users / browser
          </text>
          <text x="110" y="108" textAnchor="middle" fill="var(--color-surface-400)" fontSize="10">
            HTTPS edge request
          </text>

          <rect
            x="34"
            y="198"
            width="152"
            height="60"
            rx="8"
            fill="var(--color-brand-900)"
            stroke="var(--color-brand-500)"
            strokeWidth="2"
          />
          <text
            x="110"
            y="225"
            textAnchor="middle"
            fill="var(--color-brand-50)"
            fontSize="13"
            fontWeight="600"
          >
            nextdeploy CLI
          </text>
          <text x="110" y="242" textAnchor="middle" fill="var(--color-brand-200)" fontSize="10">
            AWS SDK v2 deploy
          </text>

          <rect
            x="275"
            y="24"
            width="565"
            height="272"
            rx="12"
            fill="none"
            stroke="var(--color-surface-700)"
            strokeWidth="1.5"
            strokeDasharray="4 4"
          />
          <text
            x="557"
            y="46"
            textAnchor="middle"
            fill="var(--color-surface-400)"
            fontSize="11"
            fontWeight="600"
          >
            AWS Cloud
          </text>

          <rect
            x="305"
            y="64"
            width="175"
            height="60"
            rx="8"
            fill="var(--color-surface-800)"
            stroke="var(--color-code-500)"
            strokeWidth="2"
          />
          <text
            x="392"
            y="91"
            textAnchor="middle"
            fill="var(--color-surface-100)"
            fontSize="13"
            fontWeight="600"
          >
            CloudFront + ACM
          </text>
          <text x="392" y="108" textAnchor="middle" fill="var(--color-surface-400)" fontSize="10">
            CDN &amp; edge TLS
          </text>

          <rect
            x="590"
            y="54"
            width="220"
            height="54"
            rx="8"
            fill="var(--color-surface-800)"
            stroke="var(--color-info-500)"
            strokeWidth="2"
          />
          <text
            x="700"
            y="78"
            textAnchor="middle"
            fill="var(--color-surface-100)"
            fontSize="13"
            fontWeight="600"
          >
            S3 bucket (OAC)
          </text>
          <text x="700" y="95" textAnchor="middle" fill="var(--color-surface-400)" fontSize="10">
            Static chunks &amp; releases
          </text>

          <rect
            x="590"
            y="132"
            width="220"
            height="58"
            rx="8"
            fill="var(--color-surface-800)"
            stroke="var(--color-warning-500)"
            strokeWidth="2"
          />
          <text
            x="700"
            y="157"
            textAnchor="middle"
            fill="var(--color-surface-100)"
            fontSize="13"
            fontWeight="600"
          >
            Lambda + bridge
          </text>
          <text x="700" y="174" textAnchor="middle" fill="var(--color-surface-400)" fontSize="10">
            SSR / API / image opt
          </text>

          <rect
            x="590"
            y="218"
            width="220"
            height="54"
            rx="8"
            fill="var(--color-surface-800)"
            stroke="var(--color-danger-500)"
            strokeWidth="2"
          />
          <text
            x="700"
            y="242"
            textAnchor="middle"
            fill="var(--color-surface-100)"
            fontSize="12"
            fontWeight="600"
          >
            AWS Secrets Manager
          </text>
          <text x="700" y="259" textAnchor="middle" fill="var(--color-surface-400)" fontSize="10">
            Encrypted app secrets
          </text>

          {/* Edges */}
          <path
            d="M 186 94 L 303 94"
            fill="none"
            stroke="var(--color-code-400)"
            strokeWidth="2"
            markerEnd="url(#aws-arrow-code)"
          />
          <text x="238" y="84" textAnchor="middle" fill="var(--color-code-400)" fontSize="10" fontWeight="600">
            HTTPS
          </text>

          <path
            d="M 480 81 L 588 81"
            fill="none"
            stroke="var(--color-code-400)"
            strokeWidth="1.5"
            markerEnd="url(#aws-arrow-code)"
          />
          <text x="534" y="72" textAnchor="middle" fill="var(--color-code-400)" fontSize="10">
            /_next/static/*
          </text>

          <path
            d="M 480 108 L 536 108 L 536 152 L 588 152"
            fill="none"
            stroke="var(--color-code-400)"
            strokeWidth="1.5"
            markerEnd="url(#aws-arrow-code)"
          />
          <text x="562" y="143" textAnchor="middle" fill="var(--color-code-400)" fontSize="10">
            SSR / API
          </text>

          <path
            d="M 700 190 L 700 216"
            fill="none"
            stroke="var(--color-surface-400)"
            strokeWidth="1.5"
            strokeDasharray="3 3"
            markerEnd="url(#aws-arrow-muted)"
          />
          <text x="710" y="207" textAnchor="start" fill="var(--color-surface-400)" fontSize="10">
            Extension :2773
          </text>

          <path
            d="M 186 228 L 520 228 L 520 172 L 588 172"
            fill="none"
            stroke="var(--color-brand-500)"
            strokeWidth="2"
            markerEnd="url(#aws-arrow-brand)"
          />
          <path
            d="M 520 228 L 520 245 L 588 245"
            fill="none"
            stroke="var(--color-brand-500)"
            strokeWidth="2"
            markerEnd="url(#aws-arrow-brand)"
          />
          <text x="360" y="218" textAnchor="middle" fill="var(--color-brand-400)" fontSize="10" fontWeight="600">
            Push secrets, S3 assets &amp; Lambda zip
          </text>
        </svg>
      </div>

      <h3 className="text-lg sm:text-xl font-semibold text-white mt-8 mb-4">
        Serverless (Cloudflare Workers)
      </h3>
      <div className="my-6 p-3 sm:p-6 bg-surface-900/50 border border-surface-800 rounded-2xl flex flex-col items-center overflow-x-auto">
        <svg viewBox="0 0 860 300" className="w-full max-w-4xl min-w-[640px]">
          <defs>
            <marker
              id="cf-arrow-brand"
              markerWidth="8"
              markerHeight="6"
              refX="7"
              refY="3"
              orientation="auto"
            >
              <polygon points="0 0, 8 3, 0 6" fill="var(--color-brand-500)" />
            </marker>
            <marker
              id="cf-arrow-code"
              markerWidth="8"
              markerHeight="6"
              refX="7"
              refY="3"
              orientation="auto"
            >
              <polygon points="0 0, 8 3, 0 6" fill="var(--color-code-400)" />
            </marker>
          </defs>

          <rect
            x="18"
            y="24"
            width="184"
            height="250"
            rx="12"
            fill="none"
            stroke="var(--color-surface-700)"
            strokeWidth="1.5"
            strokeDasharray="4 4"
          />
          <text
            x="110"
            y="46"
            textAnchor="middle"
            fill="var(--color-surface-400)"
            fontSize="11"
            fontWeight="600"
          >
            Clients &amp; local CLI
          </text>

          <rect
            x="34"
            y="64"
            width="152"
            height="60"
            rx="8"
            fill="var(--color-surface-800)"
            stroke="var(--color-info-500)"
            strokeWidth="2"
          />
          <text
            x="110"
            y="91"
            textAnchor="middle"
            fill="var(--color-surface-100)"
            fontSize="13"
            fontWeight="600"
          >
            Users / browser
          </text>
          <text x="110" y="108" textAnchor="middle" fill="var(--color-surface-400)" fontSize="10">
            HTTPS edge request
          </text>

          <rect
            x="34"
            y="184"
            width="152"
            height="60"
            rx="8"
            fill="var(--color-brand-900)"
            stroke="var(--color-brand-500)"
            strokeWidth="2"
          />
          <text
            x="110"
            y="211"
            textAnchor="middle"
            fill="var(--color-brand-50)"
            fontSize="13"
            fontWeight="600"
          >
            nextdeploy CLI
          </text>
          <text x="110" y="228" textAnchor="middle" fill="var(--color-brand-200)" fontSize="10">
            apply &amp; ship (nextcompile)
          </text>

          <rect
            x="275"
            y="24"
            width="565"
            height="250"
            rx="12"
            fill="none"
            stroke="var(--color-surface-700)"
            strokeWidth="1.5"
            strokeDasharray="4 4"
          />
          <text
            x="557"
            y="46"
            textAnchor="middle"
            fill="var(--color-surface-400)"
            fontSize="11"
            fontWeight="600"
          >
            Cloudflare global edge
          </text>

          <rect
            x="305"
            y="108"
            width="185"
            height="64"
            rx="8"
            fill="var(--color-surface-800)"
            stroke="var(--color-warning-500)"
            strokeWidth="2"
          />
          <text
            x="397"
            y="136"
            textAnchor="middle"
            fill="var(--color-surface-100)"
            fontSize="13"
            fontWeight="600"
          >
            Worker (NextServer)
          </text>
          <text x="397" y="154" textAnchor="middle" fill="var(--color-surface-400)" fontSize="10">
            workerd + nodejs_compat
          </text>

          <rect
            x="590"
            y="64"
            width="220"
            height="58"
            rx="8"
            fill="var(--color-surface-800)"
            stroke="var(--color-info-500)"
            strokeWidth="2"
          />
          <text
            x="700"
            y="89"
            textAnchor="middle"
            fill="var(--color-surface-100)"
            fontSize="13"
            fontWeight="600"
          >
            R2 bucket (ASSETS)
          </text>
          <text x="700" y="106" textAnchor="middle" fill="var(--color-surface-400)" fontSize="10">
            Static assets &amp; ISR cache
          </text>

          <rect
            x="590"
            y="180"
            width="220"
            height="58"
            rx="8"
            fill="var(--color-surface-800)"
            stroke="var(--color-code-500)"
            strokeWidth="2"
          />
          <text
            x="700"
            y="205"
            textAnchor="middle"
            fill="var(--color-surface-100)"
            fontSize="13"
            fontWeight="600"
          >
            D1 / KV / Hyperdrive
          </text>
          <text x="700" y="222" textAnchor="middle" fill="var(--color-surface-400)" fontSize="10">
            Provisioned edge bindings
          </text>

          {/* Edges */}
          <path
            d="M 186 94 L 245 94 L 245 128 L 303 128"
            fill="none"
            stroke="var(--color-code-400)"
            strokeWidth="2"
            markerEnd="url(#cf-arrow-code)"
          />
          <text x="218" y="84" textAnchor="middle" fill="var(--color-code-400)" fontSize="10" fontWeight="600">
            HTTPS
          </text>

          <path
            d="M 186 214 L 245 214 L 245 154 L 303 154"
            fill="none"
            stroke="var(--color-brand-500)"
            strokeWidth="2"
            markerEnd="url(#cf-arrow-brand)"
          />
          <text x="224" y="232" textAnchor="middle" fill="var(--color-brand-400)" fontSize="10" fontWeight="600">
            Workers API
          </text>

          <path
            d="M 490 124 L 540 124 L 540 93 L 588 93"
            fill="none"
            stroke="var(--color-code-400)"
            strokeWidth="1.5"
            markerEnd="url(#cf-arrow-code)"
          />
          <text x="540" y="82" textAnchor="middle" fill="var(--color-code-400)" fontSize="10">
            /_next/static/*
          </text>

          <path
            d="M 490 156 L 540 156 L 540 209 L 588 209"
            fill="none"
            stroke="var(--color-code-400)"
            strokeWidth="1.5"
            markerEnd="url(#cf-arrow-code)"
          />
          <text x="540" y="226" textAnchor="middle" fill="var(--color-code-400)" fontSize="10">
            Edge bindings
          </text>
        </svg>
      </div>

      <hr className="border-surface-800 my-8 sm:my-10" />

      {/* ─── UNDER THE HOOD ─── */}
      <h2 className="text-2xl sm:text-3xl font-bold text-white mb-6">Under the hood</h2>
      <div className="grid md:grid-cols-3 gap-6 my-8">
        <div className="p-6 bg-surface-900/40 border border-surface-800 rounded-2xl">
          <h3 className="text-lg font-semibold text-white mb-4 flex items-center gap-2 m-0 font-sans">
            <Terminal className="w-5 h-5 text-brand-400" /> CLI
          </h3>
          <ul className="space-y-2 text-sm text-muted-400 list-disc pl-5">
            <li>Parses the Next.js manifests and classifies routes</li>
            <li>Detects integrations from the build output</li>
            <li>Signs and verifies requests with HMAC-SHA256</li>
            <li>Writes build metadata for every deploy</li>
            <li>Stores secrets encrypted on your machine</li>
            <li>Talks to the Cloudflare API and R2, the AWS SDK, or SFTP (VPS)</li>
            <li>Updates itself from GitHub Releases</li>
          </ul>
        </div>

        <div className="p-6 bg-surface-900/40 border border-surface-800 rounded-2xl">
          <h3 className="text-lg font-semibold text-white mb-4 flex items-center gap-2 m-0 font-sans">
            <Server className="w-5 h-5 text-info-400" /> Daemon (VPS)
          </h3>
          <ul className="space-y-2 text-sm text-muted-400 list-disc pl-5">
            <li>Runs under systemd with socket and process isolation</li>
            <li>Runs as root with NoNewPrivileges and a cut-down capability set</li>
            <li>Unix socket and TCP/mTLS control plane</li>
            <li>Health checks, and picks and remembers ports</li>
            <li>Atomic swap, with rollback to the previous release</li>
            <li>Keeps the last 5 builds</li>
            <li>Reloads secrets without a restart</li>
          </ul>
        </div>

        <div className="p-6 bg-surface-900/40 border border-surface-800 rounded-2xl">
          <h3 className="text-lg font-semibold text-white mb-4 flex items-center gap-2 m-0 font-sans">
            <Cloud className="w-5 h-5 text-code-400" /> Serverless engine
          </h3>
          <ul className="space-y-2 text-sm text-muted-400 list-disc pl-5">
            <li>Cloudflare Workers with native Turbopack and React 19</li>
            <li>Streaming HTTP bridge and VFS runtime shims</li>
            <li>AWS Lambda bridge adapter (event &rarr; HTTP)</li>
            <li>CloudFront OAC and Lambda URL auth</li>
            <li>Deploy history in R2 or S3 for rollbacks</li>
            <li>Publishes Lambda versions and switches Workers over in one step</li>
            <li>Creates cloud resources idempotently, so running it again is safe</li>
          </ul>
        </div>
      </div>

      <hr className="border-surface-800 my-8 sm:my-10" />

      {/* ─── ROADMAP ─── */}
      <h2 className="text-2xl sm:text-3xl font-bold text-white mb-2">Roadmap</h2>
      <p className="text-muted-400 text-sm mb-6">
        What ships today, and what I&apos;m working on next:
      </p>

      <div className="space-y-2.5 mb-8">
        {[
          {
            label: "Cloudflare Workers: Next.js 16 Turbopack, R2, KV, Hyperdrive, streaming HTTP bridge",
            status: "v1.0 (live)",
            done: true,
          },
          {
            label: "AWS: Lambda, S3, CloudFront, ACM, Secrets Manager and ISR",
            status: "v1.0 (live)",
            done: true,
          },
          {
            label:
              "Build analysis: route classification, integration detection, ISR awareness, git provenance",
            status: "v1.0 (live)",
            done: true,
          },
          {
            label:
              "VPS: Go sidecar, atomic cutover, chunk pooling, Caddy auto-TLS, systemd hardening",
            status: "v1.0 (live)",
            done: true,
          },
          {
            label:
              "Checks before a deploy: secret cross-referencing, warnings for uncommitted changes, Lambda and Worker size checks",
            status: "v1.0 (live)",
            done: true,
          },
          {
            label: "Secrets: Doppler, AWS Secrets Manager, Cloudflare Secrets, local encrypted store",
            status: "v1.0 (live)",
            done: true,
          },
          {
            label:
              "Agent Trace: saved context for AI coding agents that works across providers, a dashboard on port 4044, and one-command takeover",
            status: "v1.0 (live)",
            done: true,
          },
          {
            label:
              "Selective CDN invalidation: clear only the routes that changed, using a diff of the ISR metadata",
            status: "Planned",
            done: false,
          },
          {
            label:
              "Deploy dashboard: route map, build trends, history and provenance for each deploy",
            status: "Planned",
            done: false,
          },
          {
            label: "GCP Cloud Run and GCS provider",
            status: "Planned",
            done: false,
          },
        ].map(({ label, status, done }) => (
          <div
            key={label}
            className="flex justify-between items-center p-3.5 rounded-lg border bg-surface-900/40 border-surface-800/90 hover:border-surface-700/80 transition-colors"
          >
            <span
              className={`text-sm ${done ? "text-surface-200" : "text-surface-400"}`}
            >
              {label}
            </span>
            <span
              className={`inline-flex items-center gap-1.5 px-2.5 py-0.5 rounded text-xs font-mono font-medium shrink-0 ml-4 ${done
                ? "bg-brand-500/10 text-brand-400 border border-brand-500/20"
                : "bg-surface-800/80 text-surface-400 border border-surface-700/80"
                }`}
            >
              <span
                className={`w-1.5 h-1.5 rounded-full ${done ? "bg-brand-400" : "bg-surface-500"
                  }`}
              />
              {status}
            </span>
          </div>
        ))}
      </div>

      <hr className="border-surface-800 my-8 sm:my-10" />

      {/* ─── ALL DOCS ─── */}
      <h2 className="text-2xl sm:text-3xl font-bold text-white mb-6">All docs</h2>
      <div className="grid sm:grid-cols-2 lg:grid-cols-3 gap-x-6 gap-y-8 mb-8 not-prose">
        {docCategories.map((category) => (
          <div key={category.title}>
            <h3 className="text-sm font-semibold text-white mb-2">{category.title}</h3>
            <ul className="space-y-1">
              {category.items
                .filter((item) => item.href !== "/docs")
                .map((item) => (
                  <li key={item.href}>
                    <Link
                      href={item.href}
                      prefetch={false}
                      className="block py-1 text-sm text-muted-400 hover:text-brand-400 transition-colors"
                    >
                      {item.title}
                    </Link>
                  </li>
                ))}
            </ul>
          </div>
        ))}
      </div>

      <DocPrevNext />
    </div>
  );
}
