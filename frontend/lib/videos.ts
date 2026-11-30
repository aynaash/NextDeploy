export type VideoCategory = "talk" | "walkthrough";

export interface VideoItem {
  id: string;
  youtubeId: string;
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
  embedUrl: string;
  thumbnailUrl: string;
  uploadDate: string;
  featured?: boolean;
}

export const VIDEOS: VideoItem[] = [
  {
    id: "nailug-6th-meetup",
    youtubeId: "DwIpTuw-AXE",
    title: "NextDeploy with Yussuf Hersi — NAILUG 6th Meetup",
    shortTitle: "NextDeploy at NAILUG 6th Meetup",
    category: "talk",
    categoryLabel: "Talk",
    speaker: "Yussuf Hersi",
    event: "Nairobi Linux Users Group (NAILUG) · 6th Meetup",
    description:
      "Live talk and demo introducing NextDeploy — how a single static Go binary deploys Next.js apps with zero platform lock-in to self-hosted Linux VPS, Cloudflare Workers, and AWS Lambda from one nextdeploy.yml.",
    tags: ["Talk", "Linux VPS", "Cloudflare Workers", "AWS Lambda"],
    url: "https://youtu.be/DwIpTuw-AXE",
    watchUrl: "https://www.youtube.com/watch?v=DwIpTuw-AXE",
    embedUrl: "https://www.youtube.com/embed/DwIpTuw-AXE",
    thumbnailUrl: "https://i.ytimg.com/vi/DwIpTuw-AXE/hqdefault.jpg",
    uploadDate: "2025-11-01T00:00:00Z",
    featured: true,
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
];

export function buildVideoJsonLd(siteUrl: string) {
  return VIDEOS.map((video) => ({
    "@type": "VideoObject",
    name: video.title,
    description: video.description,
    thumbnailUrl: video.thumbnailUrl,
    uploadDate: video.uploadDate,
    embedUrl: video.embedUrl,
    contentUrl: video.watchUrl,
    author: {
      "@type": "Person",
      name: video.speaker,
    },
    publisher: {
      "@id": `${siteUrl}/#organization`,
    },
  }));
}
