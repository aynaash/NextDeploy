/** @type {import('next').NextConfig} */
const nextConfig = {
  output: "standalone",
  experimental: {
    // /app/files uploads to R2 through a server action (4 MB app-level cap).
    serverActions: { bodySizeLimit: "5mb" },
  },
  images: {
    remotePatterns: [
      {
        protocol: "https",
        hostname: "**.youtube.com",
      },
      {
        protocol: "https",
        hostname: "**.ytimg.com",
      },
      {
        protocol: "https",
        hostname: "**.ggpht.com",
      },
    ],
  },
  // One public address: https://nextdeploy.org. The Worker also answers
  // http:// and www., which Google indexed as separate copies of the site.
  // Both rules name the production host, so localhost is never redirected.
  async redirects() {
    return [
      {
        source: "/:path*",
        has: [{ type: "host", value: "www\\.nextdeploy\\.org" }],
        destination: "https://nextdeploy.org/:path*",
        permanent: true,
      },
      {
        source: "/:path*",
        has: [
          { type: "host", value: "nextdeploy\\.org" },
          { type: "header", key: "x-forwarded-proto", value: "http" },
        ],
        destination: "https://nextdeploy.org/:path*",
        permanent: true,
      },
    ];
  },
  async headers() {
    return [
      {
        source: "/:path*",
        headers: [
          {
            key: "Content-Security-Policy",
            value:
              "frame-src 'self' https://www.youtube.com https://youtube.com https://*.youtube.com;",
          },
        ],
      },
    ];
  },
};

export default nextConfig;
