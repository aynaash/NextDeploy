import type { MetadataRoute } from "next";

export default function manifest(): MetadataRoute.Manifest {
  return {
    name: "NextDeploy: deploy Next.js to a server you own",
    short_name: "NextDeploy",
    description:
      "Open-source tool that deploys Next.js to your own VPS, AWS Lambda, or Cloudflare Workers. One config file, one Go binary, health-checked deploys and one-command rollbacks.",
    start_url: "/",
    display: "standalone",
    background_color: "#1a1917",
    theme_color: "#f29e0c",
    icons: [
      {
        src: "/favicon-16x16.png",
        sizes: "16x16",
        type: "image/png",
      },
      {
        src: "/favicon-32x32.png",
        sizes: "32x32",
        type: "image/png",
      },
      {
        src: "/android-chrome-192x192.png",
        sizes: "192x192",
        type: "image/png",
      },
      {
        src: "/android-chrome-512x512.png",
        sizes: "512x512",
        type: "image/png",
        purpose: "any",
      },
      {
        src: "/maskable-icon-512x512.png",
        sizes: "512x512",
        type: "image/png",
        purpose: "maskable",
      },
    ],
  };
}
