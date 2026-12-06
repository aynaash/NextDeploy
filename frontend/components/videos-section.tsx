"use client";

import { useState } from "react";
import Link from "next/link";
import {
  Clapperboard,
  ExternalLink,
  Mic,
  Play,
  PlayCircle,
  User,
  Video,
} from "lucide-react";
import { VIDEOS, type VideoItem } from "@/lib/videos";

function CategoryBadge({ video }: { video: VideoItem }) {
  const style =
    video.category === "talk"
      ? "bg-brand-500/10 text-brand-300 border-brand-500/30"
      : video.category === "clip"
        ? "bg-accent-500/10 text-accent-300 border-accent-500/30"
        : "bg-info-500/10 text-info-300 border-info-500/30";
  const Icon = video.category === "talk" ? Mic : video.category === "clip" ? Clapperboard : Video;
  return (
    <span
      className={`inline-flex items-center gap-1.5 px-2.5 py-0.5 rounded-full text-[11px] font-mono font-medium border ${style}`}
    >
      <Icon className="w-3 h-3" aria-hidden="true" />
      {video.categoryLabel}
    </span>
  );
}

// The home page shows the first few; /videos has all of them.
const HOME_VIDEOS = VIDEOS.slice(0, 4);

export default function VideosSection() {
  const [activeId, setActiveId] = useState<string>(HOME_VIDEOS[0].id);
  const activeVideo = HOME_VIDEOS.find((v) => v.id === activeId) ?? HOME_VIDEOS[0];

  return (
    <section
      id="videos"
      aria-labelledby="videos-talks-heading"
      className="py-16 sm:py-24 border-t border-surface-800"
    >
      <div className="max-w-6xl mx-auto px-5 sm:px-8">
        <div className="flex flex-col sm:flex-row sm:items-end justify-between gap-4 mb-10">
          <div className="max-w-2xl">
            <h2
              id="videos-talks-heading"
              className="max-w-[22ch] text-3xl sm:text-4xl font-semibold text-surface-50 tracking-[-0.025em] leading-[1.1] mb-4"
            >
              Watch it deploy.
            </h2>
            <p className="text-surface-300 text-base sm:text-lg leading-relaxed">
              Talks and walkthroughs where NextDeploy puts real apps on a VPS,
              Cloudflare Workers and AWS.
            </p>
          </div>

          <Link
            href="/videos"
            className="text-base text-surface-100 underline decoration-surface-600 underline-offset-4 hover:decoration-brand-400 shrink-0"
          >
            All videos
          </Link>
        </div>

        <div className="grid grid-cols-1 lg:grid-cols-12 gap-6 lg:gap-8 items-start">
          {/* Primary Spotlight Player */}
          <div className="lg:col-span-7 min-w-0 rounded-2xl bg-surface-900/40 border border-surface-800 overflow-hidden">
            <div className="aspect-video w-full bg-surface-950 border-b border-surface-800">
              {activeVideo.src ? (
                <video
                  key={activeVideo.id}
                  src={activeVideo.src}
                  poster={activeVideo.thumbnailUrl}
                  title={activeVideo.title}
                  controls
                  playsInline
                  preload="none"
                  className="w-full h-full bg-surface-950"
                />
              ) : (
                <iframe
                  key={activeVideo.id}
                  width="100%"
                  height="100%"
                  loading="lazy"
                  src={activeVideo.embedUrl}
                  title={activeVideo.title}
                  allow="accelerometer; autoplay; clipboard-write; encrypted-media; gyroscope; picture-in-picture; web-share"
                  allowFullScreen
                  className="w-full h-full border-none"
                />
              )}
            </div>

            <div className="p-5 sm:p-6">
              <div className="flex flex-wrap items-center gap-2.5 mb-3">
                <CategoryBadge video={activeVideo} />
                {activeVideo.event && (
                  <span className="text-xs font-mono text-surface-400">
                    {activeVideo.event}
                  </span>
                )}
              </div>

              <h3 className="text-lg sm:text-xl font-bold text-white tracking-tight mb-2">
                {activeVideo.title}
              </h3>

              <p className="text-sm text-surface-400 leading-relaxed mb-4">
                {activeVideo.description}
              </p>

              <div className="flex flex-wrap items-center justify-between gap-3 pt-4 border-t border-surface-800/80">
                <div className="flex flex-wrap items-center gap-2">
                  <span className="inline-flex items-center gap-1.5 text-xs text-surface-300 mr-1">
                    <User
                      className="w-3.5 h-3.5 text-surface-500"
                      aria-hidden="true"
                    />
                    {activeVideo.speaker}
                  </span>
                  {activeVideo.tags.map((tag) => (
                    <span
                      key={tag}
                      className="px-2 py-0.5 rounded-md text-[11px] font-mono bg-surface-800/80 text-surface-300 border border-surface-700/60"
                    >
                      {tag}
                    </span>
                  ))}
                </div>

                <a
                  href={activeVideo.url}
                  target="_blank"
                  rel="noopener noreferrer"
                  className="inline-flex items-center gap-1.5 text-xs font-mono font-medium text-brand-400 hover:text-brand-300 transition-colors"
                >
                  {activeVideo.src ? "Open the MP4" : "Watch on YouTube"}
                  <ExternalLink className="w-3.5 h-3.5" aria-hidden="true" />
                </a>
              </div>
            </div>
          </div>

          {/* Playlist / Selector Column */}
          <div className="lg:col-span-5 flex flex-col gap-3 min-w-0">
            <div className="flex items-center justify-between px-1 mb-1">
              <span className="text-sm text-surface-400">
                {HOME_VIDEOS.length} videos. Pick one to play it.
              </span>
            </div>

            {HOME_VIDEOS.map((video) => {
              const isActive = video.id === activeVideo.id;
              return (
                <button
                  key={video.id}
                  type="button"
                  onClick={() => setActiveId(video.id)}
                  aria-pressed={isActive}
                  className={`group w-full text-left p-3.5 rounded-xl border transition-all flex gap-3.5 items-start ${
                    isActive
                      ? "bg-surface-900/90 border-brand-500/50 shadow-sm"
                      : "bg-surface-900/40 border-surface-800 hover:border-surface-700 hover:bg-surface-900/70"
                  }`}
                >
                  <div className="relative w-28 sm:w-32 aspect-video rounded-lg overflow-hidden bg-surface-950 border border-surface-800 shrink-0">
                    {/* eslint-disable-next-line @next/next/no-img-element */}
                    <img
                      src={video.thumbnailUrl}
                      alt={video.title}
                      loading="lazy"
                      className="w-full h-full object-cover opacity-85 group-hover:opacity-100 transition-opacity"
                    />
                    <div className="absolute inset-0 bg-surface-950/35 flex items-center justify-center">
                      <span
                        className={`w-8 h-8 rounded-full flex items-center justify-center transition-transform group-hover:scale-105 ${
                          isActive
                            ? "bg-brand-500 text-surface-950"
                            : "bg-surface-950/80 text-white border border-surface-700"
                        }`}
                      >
                        <Play
                          className="w-3.5 h-3.5 fill-current ml-0.5"
                          aria-hidden="true"
                        />
                      </span>
                    </div>
                  </div>

                  <div className="min-w-0 flex-1">
                    <div className="flex items-center gap-2 mb-1">
                      <CategoryBadge video={video} />
                      {isActive && (
                        <span className="text-xs text-brand-300">
                          Playing
                        </span>
                      )}
                    </div>

                    <h4 className="text-sm font-semibold text-white group-hover:text-brand-300 transition-colors line-clamp-2 leading-snug mb-1">
                      {video.title}
                    </h4>

                    <p className="text-xs text-surface-400 truncate">
                      {video.event ? `${video.speaker}, ${video.event}` : video.speaker}
                    </p>
                  </div>
                </button>
              );
            })}

            <Link
              href="/videos"
              className="mt-1 p-4 rounded-xl bg-surface-900/30 border border-dashed border-surface-800 hover:border-brand-500/40 hover:bg-surface-900/60 transition-colors flex items-center justify-between gap-3 group"
            >
              <div className="flex items-center gap-3 min-w-0">
                <PlayCircle
                  className="w-5 h-5 text-brand-400 shrink-0"
                  aria-hidden="true"
                />
                <div className="min-w-0">
                  <div className="text-sm font-medium text-white group-hover:text-brand-300 transition-colors">
                    See every video
                  </div>
                  <div className="text-xs text-surface-400">
                    Or ask me to talk at your meetup
                  </div>
                </div>
              </div>
            </Link>
          </div>
        </div>
      </div>
    </section>
  );
}
