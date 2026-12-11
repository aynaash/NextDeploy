"use client";

import { useState } from "react";
import Image from "next/image";
import Link from "next/link";
import {
  ArrowRight,
  Clapperboard,
  ExternalLink,
  MessageSquare,
  Mic,
  Play,
  Twitter,
  User,
  Video,
} from "lucide-react";
import { VIDEOS, type VideoCategory, type VideoItem } from "@/lib/videos";

type FilterValue = "all" | VideoCategory;

function CategoryPill({ category, label }: { category: VideoCategory; label: string }) {
  const style =
    category === "talk"
      ? "bg-brand-500/10 text-brand-300 border-brand-500/30"
      : category === "clip"
        ? "bg-accent-500/10 text-accent-300 border-accent-500/30"
        : "bg-info-500/10 text-info-300 border-info-500/30";
  const Icon = category === "talk" ? Mic : category === "clip" ? Clapperboard : Video;
  return (
    <span
      className={`inline-flex items-center gap-1.5 px-2.5 py-0.5 rounded-full text-[11px] font-mono font-medium border ${style}`}
    >
      <Icon className="w-3 h-3" aria-hidden="true" />
      {label}
    </span>
  );
}

export default function VideosHub() {
  const [filter, setFilter] = useState<FilterValue>("all");
  const [activeId, setActiveId] = useState<string>(VIDEOS[0].id);

  const talkCount = VIDEOS.filter((v) => v.category === "talk").length;
  const walkthroughCount = VIDEOS.filter((v) => v.category === "walkthrough").length;
  const clipCount = VIDEOS.filter((v) => v.category === "clip").length;

  const filteredVideos =
    filter === "all" ? VIDEOS : VIDEOS.filter((v) => v.category === filter);

  const activeVideo: VideoItem =
    filteredVideos.find((v) => v.id === activeId) ?? filteredVideos[0] ?? VIDEOS[0];

  const filters: Array<{ value: FilterValue; label: string; count: number }> = [
    { value: "all", label: "All", count: VIDEOS.length },
    { value: "talk", label: "Talks", count: talkCount },
    { value: "walkthrough", label: "Walkthroughs", count: walkthroughCount },
    { value: "clip", label: "Clips", count: clipCount },
  ];

  const handleSelectVideo = (video: VideoItem) => {
    setActiveId(video.id);
    const playerEl = document.getElementById("featured-player");
    if (playerEl) {
      playerEl.scrollIntoView({ behavior: "smooth", block: "nearest" });
    }
  };

  return (
    <div className="bg-surface-950">
      {/* Header */}
      <section className="pt-12 sm:pt-16 pb-10 border-b border-surface-800/80">
        <div className="max-w-7xl mx-auto px-4 sm:px-6">
          <p className="text-xs font-mono font-semibold tracking-wider uppercase text-brand-400 mb-3">
            Videos &amp; Talks
          </p>
          <div className="flex flex-col lg:flex-row lg:items-end justify-between gap-6">
            <div className="max-w-2xl">
              <h1 className="text-3xl sm:text-5xl font-bold text-white tracking-tight mb-4">
                Talks, demos &amp; deployment walkthroughs
              </h1>
              <p className="text-surface-400 text-base sm:text-lg leading-relaxed">
                Watch meetup talks, live architecture deep dives, and end-to-end
                NextDeploy walkthroughs across self-hosted Linux VPS, Cloudflare
                Workers, and AWS.
              </p>
            </div>

            {/* Category filter tabs */}
            <div
              role="tablist"
              aria-label="Filter videos by category"
              className="inline-flex items-center gap-1.5 p-1 rounded-xl bg-surface-900/70 border border-surface-800 self-start"
            >
              {filters.map((f) => {
                const selected = filter === f.value;
                return (
                  <button
                    key={f.value}
                    role="tab"
                    type="button"
                    aria-selected={selected}
                    onClick={() => setFilter(f.value)}
                    className={`px-3.5 py-1.5 rounded-lg text-xs font-mono font-medium transition-colors inline-flex items-center gap-1.5 ${
                      selected
                        ? "bg-brand-500 text-surface-950 font-semibold"
                        : "text-surface-300 hover:text-white hover:bg-surface-800/70"
                    }`}
                  >
                    {f.label}
                    <span
                      className={`px-1.5 py-0.2 rounded text-[10px] ${
                        selected
                          ? "bg-surface-950/20 text-surface-950"
                          : "bg-surface-800 text-surface-400"
                      }`}
                    >
                      {f.count}
                    </span>
                  </button>
                );
              })}
            </div>
          </div>
        </div>
      </section>

      {/* Featured / Active Player */}
      <section
        id="featured-player"
        aria-labelledby="active-video-heading"
        className="py-10 sm:py-14 border-b border-surface-800/80"
      >
        <div className="max-w-7xl mx-auto px-4 sm:px-6">
          <div className="grid grid-cols-1 lg:grid-cols-12 gap-8 items-start">
            <div className="lg:col-span-8">
              <div className="aspect-video w-full rounded-2xl overflow-hidden border border-surface-800 bg-surface-900/50 shadow-2xl">
                {activeVideo.src ? (
                  <video
                    key={activeVideo.id}
                    src={activeVideo.src}
                    poster={activeVideo.thumbnailUrl}
                    title={activeVideo.title}
                    controls
                    playsInline
                    preload="metadata"
                    className="w-full h-full bg-surface-950"
                  />
                ) : (
                  <iframe
                    key={activeVideo.id}
                    width="100%"
                    height="100%"
                    src={activeVideo.embedUrl}
                    title={activeVideo.title}
                    allow="accelerometer; autoplay; clipboard-write; encrypted-media; gyroscope; picture-in-picture; web-share"
                    allowFullScreen
                    className="w-full h-full border-none"
                  />
                )}
              </div>
            </div>

            <div className="lg:col-span-4 flex flex-col justify-between rounded-2xl bg-surface-900/40 border border-surface-800 p-6">
              <div>
                <div className="flex flex-wrap items-center gap-2 mb-3">
                  <CategoryPill
                    category={activeVideo.category}
                    label={activeVideo.categoryLabel}
                  />
                  {activeVideo.featured && (
                    <span className="px-2 py-0.5 rounded-full text-[11px] font-mono bg-accent-500/10 text-accent-300 border border-accent-500/30">
                      Featured
                    </span>
                  )}
                </div>

                <h2
                  id="active-video-heading"
                  className="text-xl sm:text-2xl font-bold text-white tracking-tight mb-3"
                >
                  {activeVideo.title}
                </h2>

                {activeVideo.event && (
                  <p className="text-xs font-mono text-brand-300 mb-3">
                    {activeVideo.event}
                  </p>
                )}

                <p className="text-sm text-surface-400 leading-relaxed mb-5">
                  {activeVideo.description}
                </p>

                <div className="flex items-center gap-2 text-xs text-surface-300 mb-5">
                  <User
                    className="w-3.5 h-3.5 text-surface-500"
                    aria-hidden="true"
                  />
                  <span>Speaker: {activeVideo.speaker}</span>
                </div>

                <div className="flex flex-wrap gap-1.5 mb-6">
                  {activeVideo.tags.map((tag) => (
                    <span
                      key={tag}
                      className="px-2 py-0.5 rounded-md text-[11px] font-mono bg-surface-800/80 text-surface-300 border border-surface-700/60"
                    >
                      {tag}
                    </span>
                  ))}
                </div>
              </div>

              <div className="flex flex-col gap-2.5 pt-4 border-t border-surface-800">
                <a
                  href={activeVideo.url}
                  target="_blank"
                  rel="noopener noreferrer"
                  className="w-full px-4 py-2.5 rounded-lg bg-brand-500 hover:bg-brand-400 text-surface-950 font-semibold text-sm transition-colors inline-flex items-center justify-center gap-2"
                >
                  {activeVideo.src ? "Open the MP4" : "Watch on YouTube"}
                  <ExternalLink className="w-4 h-4" aria-hidden="true" />
                </a>
                <Link
                  href="/docs"
                  className="w-full px-4 py-2.5 rounded-lg bg-surface-900 hover:bg-surface-800 text-surface-200 font-medium text-sm border border-surface-800 transition-colors inline-flex items-center justify-center gap-2"
                >
                  Read the Documentation
                  <ArrowRight className="w-4 h-4" aria-hidden="true" />
                </Link>
              </div>
            </div>
          </div>
        </div>
      </section>

      {/* Full Grid of Videos & Talks */}
      <section className="py-12 sm:py-16 border-b border-surface-800/80">
        <div className="max-w-7xl mx-auto px-4 sm:px-6">
          <div className="flex items-center justify-between gap-4 mb-8">
            <h2 className="text-xl sm:text-2xl font-bold text-white tracking-tight">
              {filter === "all"
                ? "All Videos & Talks"
                : filter === "talk"
                  ? "Talks"
                  : filter === "clip"
                    ? "Clips"
                    : "Walkthroughs"}
            </h2>
            <span className="text-xs font-mono text-surface-500">
              {filteredVideos.length}{" "}
              {filteredVideos.length === 1 ? "video" : "videos"}
            </span>
          </div>

          <div className="grid grid-cols-1 md:grid-cols-2 gap-6">
            {filteredVideos.map((video, idx) => {
              const isActive = video.id === activeVideo.id;
              return (
                <article
                  key={video.id}
                  className={`group rounded-2xl border overflow-hidden flex flex-col transition-all ${
                    isActive
                      ? "bg-surface-900/70 border-brand-500/50"
                      : "bg-surface-900/40 border-surface-800 hover:border-surface-700"
                  }`}
                >
                  <button
                    type="button"
                    onClick={() => handleSelectVideo(video)}
                    className="relative aspect-video w-full bg-surface-950 overflow-hidden text-left"
                    aria-label={`Play ${video.title}`}
                  >
                    <Image
                      src={video.thumbnailUrl}
                      alt={video.title}
                      fill
                      sizes="(min-width: 1024px) 33vw, (min-width: 640px) 50vw, 100vw"
                      className="w-full h-full object-cover opacity-85 group-hover:opacity-100 group-hover:scale-[1.02] transition-all duration-300"
                    />
                    <div className="absolute inset-0 bg-gradient-to-t from-surface-950/80 via-surface-950/20 to-transparent flex items-center justify-center">
                      <span
                        className={`w-12 h-12 rounded-full flex items-center justify-center transition-transform group-hover:scale-110 ${
                          isActive
                            ? "bg-brand-500 text-surface-950"
                            : "bg-surface-950/85 text-white border border-surface-700"
                        }`}
                      >
                        <Play
                          className="w-5 h-5 fill-current ml-0.5"
                          aria-hidden="true"
                        />
                      </span>
                    </div>
                    <span className="absolute top-3 left-3 px-2 py-0.5 rounded-md bg-surface-950/85 border border-surface-800 text-[11px] font-mono text-surface-300">
                      #0{idx + 1}
                    </span>
                    {isActive && (
                      <span className="absolute top-3 right-3 px-2.5 py-0.5 rounded-full bg-brand-500 text-surface-950 text-[11px] font-mono font-semibold">
                        Playing above
                      </span>
                    )}
                  </button>

                  <div className="p-5 sm:p-6 flex flex-col flex-1">
                    <div className="flex flex-wrap items-center gap-2 mb-3">
                      <CategoryPill
                        category={video.category}
                        label={video.categoryLabel}
                      />
                      {video.event && (
                        <span className="text-xs font-mono text-surface-400 truncate">
                          {video.event}
                        </span>
                      )}
                    </div>

                    <h3 className="text-lg font-bold text-white tracking-tight mb-2">
                      <button
                        type="button"
                        onClick={() => handleSelectVideo(video)}
                        className="text-left hover:text-brand-300 transition-colors"
                      >
                        {video.title}
                      </button>
                    </h3>

                    <p className="text-sm text-surface-400 leading-relaxed mb-5 flex-1">
                      {video.description}
                    </p>

                    <div className="flex flex-wrap items-center justify-between gap-3 pt-4 border-t border-surface-800/80">
                      <span className="inline-flex items-center gap-1.5 text-xs text-surface-300">
                        <User
                          className="w-3.5 h-3.5 text-surface-500"
                          aria-hidden="true"
                        />
                        {video.speaker}
                      </span>

                      <div className="flex items-center gap-3">
                        <button
                          type="button"
                          onClick={() => handleSelectVideo(video)}
                          className="text-xs font-mono font-medium text-surface-200 hover:text-brand-400 transition-colors"
                        >
                          {isActive ? "Playing" : "Play here"}
                        </button>
                        <a
                          href={video.url}
                          target="_blank"
                          rel="noopener noreferrer"
                          className="inline-flex items-center gap-1 text-xs font-mono font-medium text-brand-400 hover:text-brand-300 transition-colors"
                        >
                          {video.src ? "MP4" : "YouTube"}
                          <ExternalLink
                            className="w-3 h-3"
                            aria-hidden="true"
                          />
                        </a>
                      </div>
                    </div>
                  </div>
                </article>
              );
            })}
          </div>
        </div>
      </section>

      {/* Speaking / Community CTA */}
      <section className="py-12 sm:py-16">
        <div className="max-w-4xl mx-auto px-4 sm:px-6 text-center">
          <p className="text-xs font-mono font-semibold tracking-wider uppercase text-brand-400 mb-2">
            Community &amp; Speaking
          </p>
          <h2 className="text-2xl sm:text-3xl font-bold text-white tracking-tight mb-3">
            Want a NextDeploy talk or live demo at your meetup?
          </h2>
          <p className="text-sm sm:text-base text-surface-400 max-w-xl mx-auto mb-7 leading-relaxed">
            Have a Linux user group, Next.js meetup, or podcast, or recorded a
            NextDeploy walkthrough you&apos;d like featured here? Reach out and
            we&apos;ll add it to the archive.
          </p>
          <div className="flex flex-col sm:flex-row items-center justify-center gap-3">
            <a
              href="https://twitter.com/hersiyussuf"
              target="_blank"
              rel="noopener noreferrer"
              className="px-5 py-2.5 w-full sm:w-auto rounded-lg bg-brand-500 hover:bg-brand-400 text-surface-950 font-semibold text-sm transition-colors inline-flex items-center justify-center gap-2"
            >
              <Twitter className="w-4 h-4" aria-hidden="true" />
              Message @hersiyussuf
            </a>
            <a
              href="https://discord.gg/xd9Cub9fm"
              target="_blank"
              rel="noopener noreferrer"
              className="px-5 py-2.5 w-full sm:w-auto rounded-lg bg-surface-900 hover:bg-surface-800 text-surface-200 font-medium text-sm border border-surface-800 hover:border-surface-700 transition-colors inline-flex items-center justify-center gap-2"
            >
              <MessageSquare className="w-4 h-4" aria-hidden="true" />
              Join Discord Community
            </a>
          </div>
        </div>
      </section>
    </div>
  );
}
