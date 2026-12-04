#!/usr/bin/env python3
"""Verify built Modern route prefetch against a real HTTP cache in Chromium.

Run make build-frontend-modern first, then use the same Playwright installation
as the other optional Modern browser tests. No production requests are made.
"""
import argparse
from http.server import BaseHTTPRequestHandler, ThreadingHTTPServer
import json
import mimetypes
from pathlib import Path
from html.parser import HTMLParser
from threading import Thread
import time
from urllib.parse import urlsplit

from playwright.sync_api import sync_playwright

BUILD = Path(__file__).resolve().parents[2] / "build/modern"
MODEL_API = "/api/models/display"


class HintParser(HTMLParser):
    """HintParser finds the generated inert manifest without treating HTML as a regular expression."""

    def __init__(self):
        """__init__ prepares to collect the one generated route hint."""
        super().__init__(convert_charrefs=False)
        self.active = False
        self.payload = None

    def handle_starttag(self, tag, attrs):
        """handle_starttag tracks the inert script by tag, type, and ID."""
        attributes = dict(attrs)
        self.active = tag == "script" and attributes.get("id") == "one-api-route-assets" and (
            attributes.get("type") == "application/json"
        )

    def handle_data(self, data):
        """handle_data records the JSON text from the generated script only."""
        if self.active:
            self.payload = data

    def handle_endtag(self, _tag):
        """handle_endtag ends collection after the script."""
        self.active = False


def check(browser, build, html, assets, mode, port):
    """check verifies a cold, warm, failed, mobile, or data-saving navigation."""
    requests = []

    class Handler(BaseHTTPRequestHandler):
        """Handler serves real assets with One API's cache and Vary headers and a fake JSON API."""

        def log_message(self, *_):
            """log_message keeps fixture output limited to test results."""

        def do_GET(self):
            """do_GET records real requests so HTTP cache hits can be distinguished from network transfers."""
            path = urlsplit(self.path).path
            speculative = self.headers.get("Sec-Fetch-Dest") == "empty"
            requests.append((path, speculative))
            file = (build / path.lstrip("/")).resolve()
            self.send_response(503 if mode == "failure" and path in assets and speculative else 200)
            self.send_header("Vary", "Accept, Accept-Encoding")
            if path.startswith("/api/"):
                self.send_header("Content-Type", "application/json")
                self.send_header("Cache-Control", "no-store")
                data = [] if path == MODEL_API else {"system_name": "One API"} if path == "/api/status" else ""
                body = json.dumps({"success": True, "data": data}).encode()
            elif mode == "failure" and path in assets and speculative:
                self.send_header("Cache-Control", "no-store")
                body = b""
            elif file.is_relative_to(build) and file.is_file():
                self.send_header("Content-Type", mimetypes.guess_type(file)[0] or "application/octet-stream")
                self.send_header("Cache-Control", "max-age=604800")
                if path in assets:
                    time.sleep(0.24)
                body = file.read_bytes()
            else:
                self.send_header("Content-Type", "text/html")
                self.send_header("Cache-Control", "no-cache")
                body = html.encode()
            self.send_header("Content-Length", str(len(body)))
            self.end_headers()
            self.wfile.write(body)

    mobile = mode == "touch"
    with ThreadingHTTPServer(("127.0.0.1", port), Handler) as server:
        thread = Thread(target=server.serve_forever, daemon=True)
        thread.start()
        context = browser.new_context(
            viewport={"width": 390 if mobile else 1440, "height": 900},
            is_mobile=mobile,
            has_touch=mobile,
        )
        try:
            page = context.new_page()
            if mode == "cold":
                page.add_init_script("""(() => {
                    const get = document.getElementById.bind(document);
                    document.getElementById = id => id === 'one-api-route-assets' ? null : get(id);
                })()""")
            page.set_default_timeout(8000)
            if mode == "save-data":
                page.add_init_script("Object.defineProperty(navigator, 'connection', {value: {saveData: true}})")
            page.goto(f"http://127.0.0.1:{server.server_port}", wait_until="networkidle")
            initial = {path for path, _ in requests}
            cold_assets = assets - initial
            assert any(path.startswith("/ModelsPage.") for path in cold_assets), "initial load requested Models"
            assert not any(path in assets and hint for path, hint in requests), "initial load speculated"
            if mobile:
                page.locator('header button[aria-haspopup="dialog"]:visible').first.tap()
                link = page.get_by_role("dialog").locator('a[href="/models"]')
            else:
                link = page.locator('header nav a[href="/models"]:visible').first
                link.hover()

            warm = mode in {"warm", "touch"}
            predicts = warm or mode == "failure"
            if predicts:
                page.wait_for_function(
                    """assets => assets.every(path => performance.getEntriesByType('resource')
                         .some(entry => new URL(entry.name).pathname === path))""", arg=sorted(assets))
            else:
                page.wait_for_timeout(450)  # Longer than the hover dwell.
            before = len(requests)
            assert {path for path, hint in requests[:before] if path in assets and hint} == (
                cold_assets if predicts else set()), (mode, requests)
            assert not any(path == MODEL_API for path, _ in requests[:before]), "page data was fetched before navigation"

            start = time.perf_counter()
            with page.expect_response(lambda response: urlsplit(response.url).path == MODEL_API):
                link.tap() if mobile else link.click()
            elapsed = round((time.perf_counter() - start) * 1000)
            assert urlsplit(page.url).path == "/models"
            page.wait_for_timeout(550)  # Include follow-on script loads after the data request starts.
            after = [path for path, _ in requests[before:]]
            hint_assets = [path for path in after if path in assets]
            assert sorted(hint_assets) == ([] if warm else sorted(cold_assets)), (mode, hint_assets, requests)
            return {
                "mode": mode, "click_to_models_api_ms": elapsed,
                "post_click_hint_asset_requests": len(hint_assets),
                "post_click_javascript_requests": sum(path.endswith(".js") for path in after),
            }
        finally:
            context.close()
            server.shutdown()
            thread.join()


def main():
    """main compares cold and warm clicks and checks touch, failed hints, and save-data behavior."""
    parser = argparse.ArgumentParser(description=__doc__)
    parser.add_argument("--build", type=Path, default=BUILD)
    parser.add_argument("--chromium", help="Optional path to a compatible Chromium binary.")
    parser.add_argument("--port", type=int, default=0)
    parser.add_argument("--pairs", type=int, default=3)
    args = parser.parse_args()
    args.build = args.build.resolve()
    html = (args.build / "index.html").read_text()
    manifest = HintParser()
    manifest.feed(html)
    assert manifest.payload, "Modern build did not emit route prefetch hints"
    assets = {f"/{file}" for file in json.loads(manifest.payload)["/models"]}
    assert assets, "Models route has no candidates"
    with sync_playwright() as playwright:
        browser = playwright.chromium.launch(executable_path=args.chromium, args=[
            "--no-sandbox", "--host-resolver-rules=MAP * ~NOTFOUND, EXCLUDE 127.0.0.1",
        ])
        try:
            modes = ["cold", "warm"] * args.pairs + ["touch", "failure", "save-data"]
            result = [check(browser, args.build, html, assets, mode, args.port) for mode in modes]
            print(json.dumps({"chromium": browser.version, "assets": sorted(assets), "runs": result}, indent=2))
        finally:
            browser.close()


if __name__ == "__main__":
    main()
