import os
import subprocess

PUBLIC_DIR = os.path.abspath("frontend/public")
APP_DIR = os.path.abspath("frontend/app")
os.makedirs(PUBLIC_DIR, exist_ok=True)
os.makedirs(APP_DIR, exist_ok=True)

FONT_PATH = "/System/Library/Fonts/Supplemental/Arial.ttf"

# Brand: Peek, a Go-style burrowing animal that pops its head up over the line
# the moment your app goes live (only after health checks pass). The mark and the
# mascot are the same drawing, on a 200x200 grid centred at (100, 105).
# Palette mirrors frontend/app/brand.css (warm graphite + amber, cyan mascot).

def peek(tx, ty, scale, ink="#1a1917"):
    """Peek's shapes, centred on (tx, ty) at the given scale."""
    return (
        f'<g transform="translate({tx} {ty}) scale({scale}) translate(-100 -105)">'
        '<circle cx="58" cy="78" r="14" fill="#4fc3df"/>'
        '<circle cx="142" cy="78" r="14" fill="#4fc3df"/>'
        '<path d="M36 140 A64 64 0 0 1 164 140 Z" fill="#4fc3df"/>'
        f'<circle cx="78" cy="106" r="8" fill="{ink}"/>'
        f'<circle cx="122" cy="106" r="8" fill="{ink}"/>'
        '<ellipse cx="100" cy="124" rx="10" ry="7" fill="#ffb627"/>'
        '<line x1="20" y1="142" x2="180" y2="142" stroke="#f29e0c" stroke-width="10" stroke-linecap="round"/>'
        '</g>'
    )

# 1. logo-icon.svg (512x512)
ICON_SVG = f"""<svg xmlns="http://www.w3.org/2000/svg" viewBox="0 0 512 512" width="512" height="512">
  <rect x="16" y="16" width="480" height="480" rx="112" fill="#23211e"/>
  {peek(256, 264, 2.3)}
</svg>"""

# 2. icon.svg (browser tab). Larger in its panel so it reads at 16px.
TAB_ICON_SVG = f"""<svg xmlns="http://www.w3.org/2000/svg" viewBox="0 0 128 128" width="128" height="128">
  <rect x="4" y="4" width="120" height="120" rx="28" fill="#23211e"/>
  {peek(64, 66, 0.62)}
</svg>"""

# 3. logo.svg (horizontal lockup 800x200)
LOGO_SVG = f"""<svg xmlns="http://www.w3.org/2000/svg" viewBox="0 0 800 200" width="800" height="200">
  {peek(110, 100, 0.85)}
  <text x="200" y="128" font-family="Helvetica Neue, Arial, sans-serif" font-weight="600" font-size="96" letter-spacing="-3" fill="#ece8df">nextdeploy</text>
</svg>"""

# 4. OpenGraph card 1200x630
OG_SVG = f"""<svg xmlns="http://www.w3.org/2000/svg" viewBox="0 0 1200 630" width="1200" height="630">
  <rect width="1200" height="630" fill="#1a1917"/>
  {peek(100, 92, 0.32)}
  <text x="136" y="104" font-family="Helvetica Neue, Arial, sans-serif" font-weight="600" font-size="36" letter-spacing="-1" fill="#ece8df">nextdeploy</text>
  <text font-family="Helvetica Neue, Arial, sans-serif" font-weight="600" font-size="76" letter-spacing="-2.5" fill="#f7f5f0">
    <tspan x="72" y="270">Deploy Next.js</tspan><tspan x="72" y="356">to a server</tspan><tspan x="72" y="442">you own.</tspan>
  </text>
  <text x="72" y="530" font-family="Helvetica Neue, Arial, sans-serif" font-size="30" fill="#9a9384">One command, your own server, done.</text>
  <text x="72" y="580" font-family="Menlo, monospace" font-size="24" fill="#ffb627">nextdeploy.org</text>
  {peek(900, 330, 2.0)}
</svg>"""

# 5. Wide Windows tile 620x300
WIDE_TILE_SVG = f"""<svg xmlns="http://www.w3.org/2000/svg" viewBox="0 0 620 300" width="620" height="300">
  <rect width="620" height="300" fill="#1a1917"/>
  {peek(140, 150, 0.6)}
  <text x="220" y="172" font-family="Helvetica Neue, Arial, sans-serif" font-weight="600" font-size="64" letter-spacing="-2" fill="#ece8df">nextdeploy</text>
</svg>"""

# 6. Mascot
MASCOT_SVG = """<svg xmlns="http://www.w3.org/2000/svg" viewBox="10 50 180 110" width="360" height="220" role="img" aria-label="Peek, the NextDeploy mascot">""" + peek(100, 105, 1) + """</svg>"""

# Write all vector files
with open(os.path.join(PUBLIC_DIR, "logo-icon.svg"), "w") as f:
    f.write(ICON_SVG)

with open(os.path.join(PUBLIC_DIR, "icon.svg"), "w") as f:
    f.write(TAB_ICON_SVG)

with open(os.path.join(PUBLIC_DIR, "logo.svg"), "w") as f:
    f.write(LOGO_SVG)

with open(os.path.join(PUBLIC_DIR, "mascot.svg"), "w") as f:
    f.write(MASCOT_SVG)

with open("/tmp/nd-icon.svg", "w") as f:
    f.write(ICON_SVG)

with open("/tmp/nd-logo.svg", "w") as f:
    f.write(LOGO_SVG)

with open("/tmp/nd-og.svg", "w") as f:
    f.write(OG_SVG)

with open("/tmp/nd-wide.svg", "w") as f:
    f.write(WIDE_TILE_SVG)

print("Vector SVGs written successfully.")

def run(cmd):
    print("Running:", cmd)
    subprocess.check_call(cmd, shell=True)

# 1. Favicons
run(f"rsvg-convert -w 16 -h 16 /tmp/nd-icon.svg -o {PUBLIC_DIR}/favicon-16x16.png")
run(f"rsvg-convert -w 32 -h 32 /tmp/nd-icon.svg -o {PUBLIC_DIR}/favicon-32x32.png")
run(f"rsvg-convert -w 48 -h 48 /tmp/nd-icon.svg -o {PUBLIC_DIR}/favicon-48x48.png")

# Multi-layer favicon.ico containing 16x16, 32x32, 48x48 (in app/ only to avoid public/ conflict)
run(f"magick {PUBLIC_DIR}/favicon-16x16.png {PUBLIC_DIR}/favicon-32x32.png {PUBLIC_DIR}/favicon-48x48.png {APP_DIR}/favicon.ico")

# 2. Apple Touch Icons
run(f"rsvg-convert -w 180 -h 180 /tmp/nd-icon.svg -o {PUBLIC_DIR}/apple-touch-icon.png")
run(f"cp {PUBLIC_DIR}/apple-touch-icon.png {PUBLIC_DIR}/apple-touch-icon-precomposed.png")
run(f"cp {PUBLIC_DIR}/apple-touch-icon.png {APP_DIR}/apple-icon.png")

# 3. Android / PWA Icons
run(f"rsvg-convert -w 192 -h 192 /tmp/nd-icon.svg -o {PUBLIC_DIR}/android-chrome-192x192.png")
run(f"rsvg-convert -w 512 -h 512 /tmp/nd-icon.svg -o {PUBLIC_DIR}/android-chrome-512x512.png")
run(f"cp {PUBLIC_DIR}/android-chrome-192x192.png {PUBLIC_DIR}/icon-192.png")
run(f"cp {PUBLIC_DIR}/android-chrome-512x512.png {PUBLIC_DIR}/icon-512.png")
run(f"cp {PUBLIC_DIR}/android-chrome-512x512.png {APP_DIR}/icon.png")

# Maskable icon with 10% safe area padding
run(f"magick {PUBLIC_DIR}/android-chrome-512x512.png -gravity center -background '#1a1917' -extent 570x570 -resize 512x512 {PUBLIC_DIR}/maskable-icon-512x512.png")

# 4. Windows MSApplication Tiles
run(f"rsvg-convert -w 70 -h 70 /tmp/nd-icon.svg -o {PUBLIC_DIR}/mstile-70x70.png")
run(f"rsvg-convert -w 144 -h 144 /tmp/nd-icon.svg -o {PUBLIC_DIR}/mstile-144x144.png")
run(f"rsvg-convert -w 150 -h 150 /tmp/nd-icon.svg -o {PUBLIC_DIR}/mstile-150x150.png")
run(f"rsvg-convert -w 310 -h 150 /tmp/nd-wide.svg -o {PUBLIC_DIR}/mstile-310x150.png")
run(f"rsvg-convert -w 310 -h 310 /tmp/nd-icon.svg -o {PUBLIC_DIR}/mstile-310x310.png")

# 5. OpenGraph & Twitter Cards
run(f"rsvg-convert -w 1200 -h 630 -b \'#1a1917\' /tmp/nd-og.svg -o /tmp/nd-og-raw.png")
run(f"magick /tmp/nd-og-raw.png -strip -depth 8 {PUBLIC_DIR}/og.png")
run(f"cp {PUBLIC_DIR}/og.png {APP_DIR}/opengraph-image.png")
run(f"cp {PUBLIC_DIR}/og.png {APP_DIR}/twitter-image.png")

# 6. High-Res Logo PNG
run(f"rsvg-convert -w 800 -h 200 /tmp/nd-logo.svg -o {PUBLIC_DIR}/logo.png")

# 7. browserconfig.xml
BROWSER_CONFIG = """<?xml version="1.0" encoding="utf-8"?>
<browserconfig>
  <msapplication>
    <tile>
      <square70x70logo src="/mstile-70x70.png"/>
      <square150x150logo src="/mstile-150x150.png"/>
      <wide310x150logo src="/mstile-310x150.png"/>
      <square310x310logo src="/mstile-310x310.png"/>
      <TileColor>#1a1917</TileColor>
    </tile>
  </msapplication>
</browserconfig>
"""
with open(os.path.join(PUBLIC_DIR, "browserconfig.xml"), "w") as f:
    f.write(BROWSER_CONFIG.strip() + "\n")

# 8. site.webmanifest
WEB_MANIFEST = """{
  "name": "NextDeploy",
  "short_name": "NextDeploy",
  "description": "Deploy Next.js to a server you own: a VPS, AWS, or Cloudflare Workers.",
  "start_url": "/",
  "display": "standalone",
  "background_color": "#1a1917",
  "theme_color": "#f29e0c",
  "icons": [
    {
      "src": "/favicon-16x16.png",
      "sizes": "16x16",
      "type": "image/png"
    },
    {
      "src": "/favicon-32x32.png",
      "sizes": "32x32",
      "type": "image/png"
    },
    {
      "src": "/android-chrome-192x192.png",
      "sizes": "192x192",
      "type": "image/png"
    },
    {
      "src": "/android-chrome-512x512.png",
      "sizes": "512x512",
      "type": "image/png",
      "purpose": "any"
    },
    {
      "src": "/maskable-icon-512x512.png",
      "sizes": "512x512",
      "type": "image/png",
      "purpose": "maskable"
    }
  ]
}
"""
with open(os.path.join(PUBLIC_DIR, "site.webmanifest"), "w") as f:
    f.write(WEB_MANIFEST.strip() + "\n")

print("All branding, tile, favicon, and OG assets generated successfully!")
