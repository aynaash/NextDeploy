import type { Metadata } from "next";
import Footer from "@/components/footer";
import VideosHub from "@/components/videos-hub";
import { buildVideoJsonLd } from "@/lib/videos";

const siteUrl = process.env.NEXT_PUBLIC_SITE_URL || "https://nextdeploy.org";

export const metadata: Metadata = {
  title: "Videos and talks",
  description:
    "Watch community talks, conference demos, and hands-on NextDeploy deployment walkthroughs for Linux VPS, Cloudflare Workers, and AWS.",
  alternates: {
    canonical: "/videos",
  },
  openGraph: {
    title: "Videos and talks | NextDeploy",
    description:
      "Community talks and hands-on deployment walkthroughs showing how NextDeploy ships Next.js apps to Linux VPS, Cloudflare Workers, and AWS.",
    url: `${siteUrl}/videos`,
    type: "website",
  },
};

const videosJsonLd = {
  "@context": "https://schema.org",
  "@graph": [
    {
      "@type": "CollectionPage",
      "@id": `${siteUrl}/videos#webpage`,
      url: `${siteUrl}/videos`,
      name: "Videos and talks | NextDeploy",
      description:
        "Community talks, demos, and deployment walkthroughs for NextDeploy.",
      isPartOf: {
        "@id": `${siteUrl}/#website`,
      },
    },
    ...buildVideoJsonLd(siteUrl),
  ],
};

export default function VideosPage() {
  return (
    <>
      <script
        type="application/ld+json"
        dangerouslySetInnerHTML={{ __html: JSON.stringify(videosJsonLd) }}
      />
      <main className="min-h-screen overflow-x-clip">
        <VideosHub />
        <Footer />
      </main>
    </>
  );
}
