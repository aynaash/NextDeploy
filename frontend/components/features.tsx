import Link from "next/link";
import AtomicCutoverExplorer from "@/components/atomic-cutover-explorer";
import InstallTabs from "@/components/install-tabs";
import LiveMetadataExplorer from "@/components/live-metadata-explorer";
import VideosSection from "@/components/videos-section";
import Mascot from "@/components/mascot";

const link =
  "text-surface-100 underline decoration-surface-600 underline-offset-4 hover:decoration-brand-400 focus-visible:outline-2 focus-visible:outline-offset-2 focus-visible:outline-brand-400";
const code = "font-mono text-[0.9em] text-surface-100";
const h2 =
  "max-w-[22ch] text-3xl sm:text-4xl font-semibold text-surface-50 tracking-[-0.025em] leading-[1.1]";
const lede =
  "mt-4 max-w-[62ch] text-base sm:text-lg text-surface-300 leading-relaxed";

const EXTRAS = [
  {
    title: "Roll back in one command",
    command: "nextdeploy rollback --to <sha>",
    body: "Every release gets its own folder on the server and the last five stay around. A rollback goes through the same health check as a deploy.",
    href: "/docs/vps/rollback",
    linkText: "How rollbacks work",
  },
  {
    title: "Old tabs keep working",
    command: "shared_static",
    body: "Someone with your site open in an old tab would normally hit a ChunkLoadError after you deploy. NextDeploy keeps old JS chunks around across releases, so they don't.",
    href: "/docs/vps/chunk-pooling",
    linkText: "Chunk pooling",
  },
  {
    title: "A small cache in front of Node",
    command: "gosidecar",
    body: "Turn it on and Go serves your prerendered HTML and RSC from memory, and handles /_next/image too. If it falls over, Caddy sends traffic straight back to Node.",
    href: "/docs/vps/go-sidecar",
    linkText: "The Go sidecar",
  },
  {
    title: "A locked-down server",
    command: "User=nextdeploy",
    body: "Caddy runs the Coraza WAF with the OWASP rules. It logs attacks by default and blocks them when you set waf.mode: block, and then Fail2Ban bans IPs that keep getting blocked. Your app runs as an unprivileged systemd user. Secrets live in a file only that user can read.",
    href: "/docs/concepts/security",
    linkText: "The security model",
  },
  {
    title: "Notes for your AI agent",
    command: "nextdeploy trace ui",
    body: "Your coding agent forgets everything when the session ends. NextDeploy saves what it was doing, the prompts it saw and the files it touched, so you or the next agent can pick up where it stopped.",
    href: "/docs/agent-trace/architecture",
    linkText: "Agent Trace and MCP",
  },
  {
    title: "CI that knows where you deploy",
    command: "nextdeploy generate-ci --preview",
    body: "You get a GitHub Actions or GitLab workflow that reads your target from nextdeploy.yml, fails the PR when your infrastructure drifted, and gives every PR its own preview Worker.",
    href: "/docs/operations/ci-cd",
    linkText: "CI/CD",
  },
];

const COMPARISON_ROWS = [
  {
    feature: "New Next.js releases",
    nextdeploy:
      "Reads the Turbopack output directly with a Go adapter. Works the day Next.js ships.",
    paas: "OpenNext-style webpack shims break when Next.js internals change, like React vendoring in 16.4",
    diy: "A Node server or Docker build you keep patching by hand",
  },
  {
    feature: "Who owns it, what it costs",
    nextdeploy: "Your own VPS, AWS, or Cloudflare account. No platform fee.",
    paas: "Per-seat pricing plus bandwidth and build markups",
    diy: "Your servers, plus glue scripts you have to babysit",
  },
  {
    feature: "Deploying without downtime",
    nextdeploy:
      "Health check first, then an atomic folder swap. Old chunks stay around.",
    paas: "Handled by the vendor",
    diy: "Hand-rolled Nginx/Caddy, and broken chunks after every deploy",
  },
  {
    feature: "Switching providers",
    nextdeploy: "Change the target in nextdeploy.yml",
    paas: "You are stuck with what the vendor gives you",
    diy: "Rewrite your Terraform/Docker for each provider",
  },
  {
    feature: "Picking up after an AI agent",
    nextdeploy: "Saved traces in .nextdeploy/trace/ and an MCP server",
    paas: "Nothing built in",
    diy: "Nothing built in",
  },
  {
    feature: "Server security",
    nextdeploy:
      "Coraza WAF, Fail2Ban, a hardened systemd unit and signed daemon calls",
    paas: "Handled by the vendor",
    diy: "Firewall, WAF and systemd units you configure yourself",
  },
];

const GUIDES = [
  { title: "Install NextDeploy", href: "/docs/getting-started/installation" },
  {
    title: "Your first VPS deploy",
    href: "/docs/getting-started/vps-quickstart",
  },
  {
    title: "Deploy to Cloudflare Workers",
    href: "/docs/getting-started/cloudflare-quickstart",
  },
  { title: "Deploy to AWS", href: "/docs/getting-started/aws-quickstart" },
  { title: "How a deploy works", href: "/docs/concepts/how-it-works" },
  { title: "Every option in nextdeploy.yml", href: "/docs/config/reference" },
  { title: "Things that go wrong", href: "/docs/reference/troubleshooting" },
  { title: "What it can't do yet", href: "/docs/reference/limitations" },
];

export default function Features() {
  return (
    <div className="bg-surface-950">
      {/* The cutover: what a deploy actually does on the server. */}
      <section aria-labelledby="cutover-heading" className="py-16 sm:py-24">
        <div className="max-w-6xl mx-auto px-5 sm:px-8">
          <h2 id="cutover-heading" className={h2}>
            Here&apos;s what happens when you ship.
          </h2>
          <p className={lede}>
            Every deploy to a VPS walks through the same five steps. Your old
            release keeps serving traffic until the new one passes a TCP check
            and an HTTP check. If the new one fails, your users never see it.
            Click through the steps below.
          </p>
          <div className="mt-10">
            <AtomicCutoverExplorer />
          </div>
        </div>
      </section>

      {/* Day-one Next.js support. */}
      <section
        aria-labelledby="day-one-heading"
        className="py-16 sm:py-24 border-t border-surface-800"
      >
        <div className="max-w-6xl mx-auto px-5 sm:px-8 grid gap-6 lg:grid-cols-[1fr_1.2fr] lg:gap-16">
          <h2 id="day-one-heading" className={h2}>
            Next.js ships a new version. Your deploy keeps working.
          </h2>
          <div className="max-w-[62ch] text-base sm:text-lg text-surface-300 leading-relaxed space-y-4">
            <p>
              OpenNext squeezes Next.js into Cloudflare Workers by wrapping the
              webpack build. That works until Next.js changes its internals,
              like it did with React vendoring in 16.4, and then the wrapper
              breaks.
            </p>
            <p>
              NextDeploy doesn&apos;t wrap anything. It takes the Turbopack
              standalone output as it is and bundles its own Worker with a Go
              adapter. There is no JS shim, no webpack and no second copy of
              React to fight with.
            </p>
            <p className="text-base">
              <Link
                href="/docs/advanced/nextjs-16-turbopack-on-cloudflare"
                className={link}
              >
                How Next.js 16.4 runs on Cloudflare Workers
              </Link>
            </p>
          </div>
        </div>
      </section>

      {/* The smaller things that make it feel finished. */}
      <section
        aria-labelledby="extras-heading"
        className="py-16 sm:py-24 border-t border-surface-800"
      >
        <div className="max-w-6xl mx-auto px-5 sm:px-8">
          <h2 id="extras-heading" className={h2}>
            The small things you&apos;d otherwise write yourself.
          </h2>
          <dl className="mt-12 grid gap-x-12 gap-y-12 md:grid-cols-2">
            {EXTRAS.map((item) => (
              <div key={item.title} className="max-w-[54ch]">
                <dt className="text-lg font-semibold text-surface-50">
                  {item.title}
                </dt>
                <dd className="mt-2 text-surface-300 leading-relaxed">
                  <code className="block mb-3 font-mono text-sm text-brand-300">
                    {item.command}
                  </code>
                  {item.body}{" "}
                  <Link href={item.href} className={link}>
                    {item.linkText}
                  </Link>
                </dd>
              </div>
            ))}
          </dl>
        </div>
      </section>

      {/* This site's own build metadata. */}
      <section
        aria-labelledby="metadata-heading"
        className="py-16 sm:py-24 border-t border-surface-800"
      >
        <div className="max-w-6xl mx-auto px-5 sm:px-8">
          <h2 id="metadata-heading" className={h2}>
            This site is deployed with NextDeploy. Here&apos;s its build.
          </h2>
          <p className={lede}>
            Every time this site builds, its real{" "}
            <code className={code}>.nextdeploy/metadata.json</code> and{" "}
            <code className={code}>build.lock</code> land here. Click around.
            Your browser&apos;s requests get matched against the route table, so
            you can see where each one actually went. You can also read the{" "}
            <a
              href="/nextdeploy-metadata.json"
              target="_blank"
              rel="noopener noreferrer"
              className={link}
            >
              raw file
            </a>{" "}
            or the{" "}
            <Link href="/routes" className={link}>
              routes lab
            </Link>
            .
          </p>
          <div className="mt-10">
            <LiveMetadataExplorer />
          </div>
        </div>
      </section>

      {/* Comparison. */}
      <section
        aria-labelledby="compare-heading"
        className="py-16 sm:py-24 border-t border-surface-800"
      >
        <div className="max-w-6xl mx-auto px-5 sm:px-8">
          <h2 id="compare-heading" className={h2}>
            NextDeploy, a managed platform, or your own scripts.
          </h2>
          <p className={lede}>
            A managed platform is less work if you are happy to pay for it. Your
            own scripts give you full control if you have the time. NextDeploy
            sits in between.
          </p>

          {/* Small screens: one block per question. */}
          <div className="mt-10 md:hidden space-y-10">
            {COMPARISON_ROWS.map((row) => (
              <div key={row.feature}>
                <h3 className="font-semibold text-surface-50">{row.feature}</h3>
                <dl className="mt-3 space-y-3 text-sm leading-relaxed">
                  <div>
                    <dt className="text-brand-300">NextDeploy</dt>
                    <dd className="text-surface-100">{row.nextdeploy}</dd>
                  </div>
                  <div>
                    <dt className="text-surface-400">A managed platform</dt>
                    <dd className="text-surface-300">{row.paas}</dd>
                  </div>
                  <div>
                    <dt className="text-surface-400">Your own scripts</dt>
                    <dd className="text-surface-300">{row.diy}</dd>
                  </div>
                </dl>
              </div>
            ))}
          </div>

          {/* Larger screens: a plain table. */}
          <div className="mt-10 hidden md:block">
            <table className="w-full text-left border-collapse text-sm leading-relaxed">
              <thead>
                <tr className="border-b border-surface-700">
                  <th
                    scope="col"
                    className="py-3 pr-6 font-normal text-surface-400 w-[20%]"
                  >
                    <span className="sr-only">Question</span>
                  </th>
                  <th
                    scope="col"
                    className="py-3 pr-6 font-semibold text-brand-300 w-[30%]"
                  >
                    NextDeploy
                  </th>
                  <th
                    scope="col"
                    className="py-3 pr-6 font-semibold text-surface-200 w-[25%]"
                  >
                    A managed platform
                  </th>
                  <th
                    scope="col"
                    className="py-3 font-semibold text-surface-200 w-[25%]"
                  >
                    Your own scripts
                  </th>
                </tr>
              </thead>
              <tbody>
                {COMPARISON_ROWS.map((row) => (
                  <tr
                    key={row.feature}
                    className="border-b border-surface-800 align-top"
                  >
                    <th
                      scope="row"
                      className="py-4 pr-6 font-semibold text-surface-50"
                    >
                      {row.feature}
                    </th>
                    <td className="py-4 pr-6 text-surface-100">
                      {row.nextdeploy}
                    </td>
                    <td className="py-4 pr-6 text-surface-400">{row.paas}</td>
                    <td className="py-4 text-surface-400">{row.diy}</td>
                  </tr>
                ))}
              </tbody>
            </table>
          </div>
        </div>
      </section>

      <VideosSection />

      {/* Where to read next. */}
      <section
        aria-labelledby="guides-heading"
        className="py-16 sm:py-24 border-t border-surface-800"
      >
        <div className="max-w-6xl mx-auto px-5 sm:px-8 grid gap-8 lg:grid-cols-[1fr_1.2fr] lg:gap-16">
          <h2 id="guides-heading" className={h2}>
            Where to read next.
          </h2>
          <ul className="grid sm:grid-cols-2 gap-x-10 gap-y-3 text-base">
            {GUIDES.map((guide) => (
              <li key={guide.href}>
                <Link href={guide.href} className={link}>
                  {guide.title}
                </Link>
              </li>
            ))}
          </ul>
        </div>
      </section>

      {/* Closing install. */}
      <section
        aria-labelledby="cta-heading"
        className="py-20 sm:py-28 border-t border-surface-800"
      >
        <div className="max-w-6xl mx-auto px-5 sm:px-8 grid gap-12 lg:grid-cols-[1.4fr_1fr] lg:items-end">
          <div>
            <h2 id="cta-heading" className={h2}>
              Go deploy something.
            </h2>
            <p className={lede}>
              Install the binary and put your Next.js app on your own VPS, AWS,
              or Cloudflare. It takes a few minutes. It&apos;s open source under
              the MIT license, so you can read every line of what runs on your
              server.
            </p>
            <div className="mt-10 max-w-3xl">
              <InstallTabs />
            </div>
            <p className="mt-8 text-base text-surface-300">
              <Link href="/docs" className={link}>
                Read the docs
              </Link>
              <span className="mx-3 text-surface-600" aria-hidden="true">
                /
              </span>
              <a
                href="https://github.com/aynaash/NextDeploy"
                target="_blank"
                rel="noopener noreferrer"
                className={link}
              >
                Star it on GitHub
              </a>
            </p>
          </div>
          <figure className="max-w-sm">
            <Mascot className="w-full h-auto" />
            <figcaption className="mt-3 text-sm text-surface-400 leading-relaxed">
              This is Peek. It only pops its head up once your new release
              has passed its health checks. Until then, the old one keeps
              serving.
            </figcaption>
          </figure>
        </div>
      </section>
    </div>
  );
}
