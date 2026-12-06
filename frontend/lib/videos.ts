export type VideoCategory = "talk" | "walkthrough" | "clip";

export interface VideoItem {
  id: string;
  /** Set for YouTube videos. */
  youtubeId?: string;
  /** Set for self-hosted clips: an MP4 path under /public. */
  src?: string;
  /** ISO 8601 duration, for self-hosted clips. */
  duration?: string;
  title: string;
  shortTitle: string;
  category: VideoCategory;
  categoryLabel: string;
  speaker: string;
  event?: string;
  description: string;
  tags: string[];
  url: string;
  watchUrl: string;
  embedUrl?: string;
  thumbnailUrl: string;
  uploadDate: string;
  featured?: boolean;
}

export const VIDEOS: VideoItem[] = [
  {
    ...clip(
      "nextdeploy-intro",
      "NextDeploy in 3 minutes",
      "I used to deploy Rails with Kamal: one command, my own server, done. This is how NextDeploy brings that to Next.js. One nextdeploy.yml, prepare the server once, ship with health checks, roll back in under a second, on a VPS, AWS or Cloudflare.",
      ["Linux VPS", "AWS Lambda", "Cloudflare Workers"],
    ),
    categoryLabel: "Intro",
    duration: "PT3M",
    featured: true,
  },
  {
    id: "why-your-website-breaks-after-update",
    youtubeId: "XYOL8b529yM",
    title: "Why your website breaks right after you update it",
    shortTitle: "Why your site breaks after an update",
    category: "walkthrough",
    categoryLabel: "Explainer",
    speaker: "Yussuf Hersi",
    description:
      "You ship an update, and someone who already had your site open clicks a button and gets an error. Why that happens, and how NextDeploy keeps it from happening.",
    tags: ["Explainer", "Version Skew", "ChunkLoadError"],
    url: "https://youtu.be/XYOL8b529yM",
    watchUrl: "https://www.youtube.com/watch?v=XYOL8b529yM",
    embedUrl: "https://www.youtube.com/embed/XYOL8b529yM",
    thumbnailUrl: "https://i.ytimg.com/vi/XYOL8b529yM/hqdefault.jpg",
    uploadDate: "2026-12-05T18:14:58-08:00",
  },
  {
    id: "nailug-6th-meetup",
    youtubeId: "DwIpTuw-AXE",
    title: "NextDeploy with Yussuf Hersi: NAILUG 6th Meetup",
    shortTitle: "NextDeploy at NAILUG 6th Meetup",
    category: "talk",
    categoryLabel: "Talk",
    speaker: "Yussuf Hersi",
    event: "Nairobi Linux Users Group (NAILUG) · 6th Meetup",
    description:
      "Live talk and demo introducing NextDeploy: how a single static Go binary deploys Next.js apps with zero platform lock-in to self-hosted Linux VPS, Cloudflare Workers, and AWS Lambda from one nextdeploy.yml.",
    tags: ["Talk", "Linux VPS", "Cloudflare Workers", "AWS Lambda"],
    url: "https://youtu.be/DwIpTuw-AXE",
    watchUrl: "https://www.youtube.com/watch?v=DwIpTuw-AXE",
    embedUrl: "https://www.youtube.com/embed/DwIpTuw-AXE",
    thumbnailUrl: "https://i.ytimg.com/vi/DwIpTuw-AXE/hqdefault.jpg",
    uploadDate: "2025-11-01T00:00:00Z",
  },
  {
    id: "vps-zero-downtime-walkthrough",
    youtubeId: "Vk8ttyWwqE8",
    title: "Zero-Downtime VPS Deployment Walkthrough",
    shortTitle: "Zero-Downtime VPS Walkthrough",
    category: "walkthrough",
    categoryLabel: "Walkthrough",
    speaker: "Yussuf Hersi",
    description: "...",
    tags: ["Walkthrough", "Linux VPS", "Zero-Downtime", "Caddy"],
    url: "https://youtu.be/Vk8ttyWwqE8",
    watchUrl: "https://www.youtube.com/watch?v=Vk8ttyWwqE8",
    embedUrl: "https://www.youtube.com/embed/Vk8ttyWwqE8",
    thumbnailUrl: "https://i.ytimg.com/vi/Vk8ttyWwqE8/hqdefault.jpg",
    uploadDate: "2025-11-01T00:00:00Z",
  },
  clip(
    "nextdeploy",
    "NextDeploy in 21 seconds",
    "One nextdeploy.yml and one command. Your Next.js app goes to a VPS, AWS, or Cloudflare that you own.",
    ["Linux VPS", "AWS Lambda", "Cloudflare Workers"],
  ),
  clip(
    "zero-downtime",
    "Deploy without dropping a request",
    "The new release starts on a spare port and has to pass a TCP check and GET /api/health before any traffic moves. Requests already in flight finish on the old release.",
    ["Linux VPS", "Zero-Downtime"],
  ),
  clip(
    "rollback",
    "Undo a bad deploy in under a second",
    "Your server keeps the last 5 releases. nextdeploy rollback swaps a symlink back to one of them. No rebuild.",
    ["Linux VPS", "Rollback"],
  ),
  clip(
    "build-metadata",
    "It reads your app before it ships it",
    "nextdeploy build reads your .next output, sorts every route, and writes it all to metadata.json. If an SDK in your build has no secret set, you hear about it before the deploy.",
    ["Build Metadata", "Secrets"],
  ),
  clip(
    "no-chunkloaderror",
    "No ChunkLoadError after you deploy",
    "Old JS chunks stay in one shared pool on your server, so tabs people already have open keep working after the new version goes live.",
    ["Linux VPS", "Version Skew"],
  ),
];

/** A short self-hosted clip from public/videos/clips/<id>.mp4 and <id>.jpg. */
function clip(id: string, title: string, description: string, tags: string[]): VideoItem {
  const src = `/videos/clips/${id}.mp4`;
  return {
    id: `clip-${id}`,
    src,
    title,
    shortTitle: title,
    category: "clip",
    categoryLabel: "Clip",
    speaker: "Yussuf Hersi",
    description,
    tags: ["Clip", ...tags],
    url: src,
    watchUrl: src,
    thumbnailUrl: `/videos/clips/${id}.jpg`,
    uploadDate: "2026-12-06T00:00:00Z",
    duration: "PT21S",
  };
}

export function buildVideoJsonLd(siteUrl: string) {
  return VIDEOS.map((video) => ({
    "@type": "VideoObject",
    name: video.title,
    description: video.description,
    uploadDate: video.uploadDate,
    ...(video.src
      ? {
          thumbnailUrl: `${siteUrl}${video.thumbnailUrl}`,
          contentUrl: `${siteUrl}${video.src}`,
          duration: video.duration,
        }
      : {
          thumbnailUrl: video.thumbnailUrl,
          embedUrl: video.embedUrl,
          contentUrl: video.watchUrl,
        }),
    author: {
      "@type": "Person",
      name: video.speaker,
    },
    publisher: {
      "@id": `${siteUrl}/#organization`,
    },
  }));
}
