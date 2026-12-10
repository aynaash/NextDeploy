import type { ReactNode } from "react";

export const metadata = { title: "ndsim" };

export default function RootLayout({ children }: { children: ReactNode }) {
  return (
    <html lang="en">
      <body>{children}</body>
    </html>
  );
}
