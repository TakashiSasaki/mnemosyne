"""Optional end-to-end checks. No MCP request or OS-level installation."""
import argparse
from pathlib import Path
import tempfile
from playwright.sync_api import sync_playwright

parser = argparse.ArgumentParser(description=__doc__)
parser.add_argument("origin", help="HTTPS origin of the public page")
parser.add_argument("--chromium", help="Path to Chromium executable")
args = parser.parse_args()
origin = args.origin.rstrip("/")
with tempfile.TemporaryDirectory() as temp, sync_playwright() as pw:
    context = pw.chromium.launch_persistent_context(
        user_data_dir=temp, executable_path=args.chromium, locale="ja-JP")
    try:
        page = context.new_page()
        page.set_default_timeout(8000)
        errors = []
        page.on("pageerror", lambda err: errors.append(str(err)))
        page.on("console", lambda msg: errors.append(msg.text) if msg.type == "error" else None)
        page.goto(origin+"/", wait_until="networkidle")
        page.wait_for_function("navigator.serviceWorker.controller !== null")
        page.wait_for_selector("#chart button")
        cdp = context.new_cdp_session(page)
        manifest = context.request.get(origin + "/manifest.webmanifest")
        assert manifest.headers.get("content-type", "").split(";")[0] == "application/manifest+json"
        assert not cdp.send("Page.getAppManifest")["errors"]
        assert not cdp.send("Page.getInstallabilityErrors")["installabilityErrors"]
        page.wait_for_function("typeof promptEvent === 'object'", timeout=15000)
        print("Chromium accepted the manifest, icons and worker and offered installation")
        for width in (1440, 1024, 768, 560, 430, 390, 375, 360, 320):
            page.set_viewport_size({"width":width, "height":800})
            assert page.evaluate("document.documentElement.scrollWidth <= innerWidth"), width
            assert page.locator("#install").is_visible()
        assert len(set(page.locator(".repos a").evaluate_all("nodes => nodes.map(a=>a.href)"))) == 4
        original = page.locator("#next").inner_text()
        page.click('[data-zone="JST"]')
        assert page.locator("#next").inner_text() != original
        page.click('[data-zone="UTC"]')
        assert page.locator("#next").inner_text() == original
        page.locator("#chart button").first.click()
        assert page.locator("#chart button").first.get_attribute("aria-pressed") == "true"
        first = page.locator("#selected").inner_text()
        with page.expect_response(origin+"/status.json") as response:
            page.click("#refresh")
        assert response.value.ok and response.value.headers["cache-control"] == "no-store"
        assert first == page.locator("#selected").inner_text()
        # Exercise the manual guide and both outcomes without installing on the host.
        page.evaluate("promptEvent = undefined")
        page.click("#install")
        assert page.locator("#guide").is_visible()
        page.locator("#guide form button").click()
        for outcome in ("dismissed", "accepted"):
            page.evaluate("""outcome => {
                const e=new Event('beforeinstallprompt',{cancelable:true});
                window.didPrompt=false;
                e.prompt=async()=>{window.didPrompt=true;};
                e.userChoice=Promise.resolve({outcome});
                window.dispatchEvent(e);
            }""", outcome)
            page.click("#install")
            assert page.evaluate("window.didPrompt")
            assert page.locator("#install").is_disabled() == (outcome == "accepted")
        # Accepting a prompt starts the operation. The browser confirms it separately.
        assert page.locator("#installed").is_hidden()
        assert page.locator("#install").inner_text() == "確認中…"
        page.evaluate("window.dispatchEvent(new Event('appinstalled'))")
        page.locator("#installed").wait_for()
        assert page.locator("#install").is_hidden()
        assert page.locator("#installed").inner_text() == "インストール済み"

        # A normal browser tab should track its own PWA across install and removal.
        page.evaluate("""() => {
            window.related = [{platform:'webapp', id:location.origin+'/', url:location.origin+'/manifest.webmanifest'}];
            Object.defineProperty(navigator, 'getInstalledRelatedApps', {
                configurable:true, value:async () => window.related
            });
            return checkInstall();
        }""")
        for width in (1440, 375, 320):
            page.set_viewport_size({"width":width, "height":800})
            assert page.locator("#installed").is_visible()
            assert page.evaluate("document.documentElement.scrollWidth <= innerWidth")
        page.evaluate("""() => {
            window.related = [{platform:'webapp',id:'/another-app'},
                              {platform:'play',url:'/manifest.webmanifest'}];
            window.dispatchEvent(new Event('focus'));
        }""")
        page.locator("#install").wait_for()
        assert page.locator("#installed").is_hidden()
        page.evaluate("""() => {
            window.related = [{platform:'webapp',url:'/manifest.webmanifest'}];
            window.dispatchEvent(new Event('focus'));
        }""")
        page.locator("#installed").wait_for()
        page.evaluate("""() => {
            window.related = [];
            window.dispatchEvent(new Event('focus'));
        }""")
        page.locator("#install").wait_for()
        assert page.locator("#installed").is_hidden()
        page.evaluate("""() => {
            Object.defineProperty(navigator, 'getInstalledRelatedApps', {value:undefined});
            Object.defineProperty(navigator, 'standalone', {value:true});
            return checkInstall();
        }""")
        assert page.locator("#installed").is_visible()
        assert page.locator("#install").is_hidden()
        assert not errors, errors
        print("Verified install confirmation, matching app, removal and standalone display")
        paths = page.evaluate("""async () => (await (await caches.open((await caches.keys())
              .find(key=>key.startsWith('mnemosyne-public-shell-')))).keys())
              .map(item=>new URL(item.url).pathname)""")
        assert len(paths) == 12 and not set(paths) & {"/mcp","/healthz","/status.json"}
        context.set_offline(True)
        page.locator("#notice").filter(has_text="オフライン").wait_for()
        page.reload(wait_until="load")
        # Some Chromium versions reset navigator.onLine after cached navigation.
        # A failed fetch must still hide all previous results with a visible notice.
        page.locator("#notice").wait_for()
        assert any(word in page.locator("#notice").inner_text()
                   for word in ("オフライン", "取得できません"))
        assert page.locator("#total").inner_text() == "—"
        assert page.locator("#service").inner_text() == "確認不可"
        context.set_offline(False)
        if not page.locator("#chart button").count():
            page.click("#refresh")
        page.wait_for_selector("#chart button")
        print("Layout, links, controls, installation UI, cache isolation and recovery passed")
    finally:
        context.close()
