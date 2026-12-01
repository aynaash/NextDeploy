import Link from "next/link";
import { Suspense } from "react";
import GitHubStarButton from "./github-star-button";
import MobileNav from "./mobile-nav";
import Logo from "./logo";
import NavContainer from "./nav-container";

export default function Navbar() {
  return (
    <nav className="sticky top-0 z-50 w-full border-b border-surface-800 bg-surface-950/80 backdrop-blur-md">
      <NavContainer>
        <div className="flex items-center gap-8">
          <Link href="/" className="flex items-center">
            <Logo variant="horizontal" size="sm" />
          </Link>

          <div className="hidden md:flex items-center gap-6">
            <Link
              href="/docs"
              className="text-sm font-medium text-muted-400 hover:text-white transition-colors"
            >
              Docs
            </Link>
            <Link
              href="/videos"
              className="text-sm font-medium text-muted-400 hover:text-white transition-colors"
            >
              Videos
            </Link>
            <Link
              href="/routes"
              className="text-sm font-medium text-muted-400 hover:text-white transition-colors"
            >
              Routes lab
            </Link>
            <a
              href="https://github.com/aynaash/NextDeploy"
              target="_blank"
              rel="noopener noreferrer"
              className="text-sm font-medium text-muted-400 hover:text-white transition-colors"
            >
              GitHub
            </a>
          </div>
        </div>

        <div className="flex items-center gap-3 sm:gap-4">
          <div className="hidden sm:block">
            <Suspense
              fallback={
                <div className="w-32 h-9 bg-surface-800 rounded-lg animate-pulse" />
              }
            >
              <GitHubStarButton />
            </Suspense>
          </div>

          <Link
            href="/docs/getting-started/installation"
            className="hidden sm:flex items-center justify-center px-4 py-2 rounded-md bg-brand-500 hover:bg-brand-400 text-surface-950 text-sm font-semibold transition-colors"
          >
            Install
          </Link>

          <MobileNav />
        </div>
      </NavContainer>
    </nav>
  );
}
