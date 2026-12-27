"""Render the original vector mark with Playwright Chromium. No network access."""
import argparse
from base64 import b64decode
from pathlib import Path
from struct import pack
from playwright.sync_api import sync_playwright

root = Path(__file__).resolve().parents[1] / "public"
args = argparse.ArgumentParser(description=__doc__)
args.add_argument("--chromium", help="Optional path to a Chromium executable")
browser = args.parse_args()
with sync_playwright() as p:
    with p.chromium.launch(executable_path=browser.chromium) as chrome:
        page = chrome.new_page()
        page.context.set_offline(True)
        svg = (root / "favicon.svg").read_text()

        def render(size, kind="any"):
            result = page.evaluate("""async ([svg, size, kind]) => {
                const image = new Image();
                image.src = 'data:image/svg+xml,'+encodeURIComponent(svg);
                await image.decode();
                const canvas = document.createElement('canvas');
                canvas.width = canvas.height = size;
                const ctx = canvas.getContext('2d');
                if (kind !== 'any') {
                    ctx.fillStyle = '#0b3234';
                    ctx.fillRect(0, 0, size, size);
                }
                const padding = kind === 'maskable' ? size / 10 : 0;
                ctx.drawImage(image, padding, padding, size-2*padding, size-2*padding);
                return canvas.toDataURL().split(',')[1];
            }""", [svg, size, kind])
            return b64decode(result)

        for pixels in (192, 512):
            for kind in ("any", "maskable"):
                (root / f"icons/{kind}-{pixels}.png").write_bytes(render(pixels, kind))
        (root / "apple-touch-icon.png").write_bytes(render(180, "apple"))
        layers = [(size, render(size)) for size in (16, 32, 48)]
        table = pack("<HHH", 0, 1, len(layers))
        offset = 6 + 16 * len(layers)
        for size, image in layers:
            table += pack("<BBBBHHII", size, size, 0, 0, 1, 32, len(image), offset)
            offset += len(image)
        (root / "favicon.ico").write_bytes(table + b"".join(image for _, image in layers))
