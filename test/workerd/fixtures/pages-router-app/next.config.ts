import type { NextConfig } from "next";

const nextConfig: NextConfig = {
  output: "standalone",
  i18n: { locales: ["en", "fr"], defaultLocale: "en" },
};

export default nextConfig;
