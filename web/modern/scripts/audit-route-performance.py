#!/usr/bin/env python3
"""Compare Modern route-load performance and behavior in two real production builds.

Build both revisions, then run this optional qualification with Playwright and
Chromium installed. The loopback-only API fixtures do not perform real writes
or call external providers. Timing is a controlled cold-load measurement, not RUM.
"""
from collections import Counter
from dataclasses import dataclass
from hashlib import sha256
from http.server import BaseHTTPRequestHandler, ThreadingHTTPServer
from pathlib import Path
from statistics import median
from threading import Thread
from urllib.parse import urlsplit
import argparse
import json
import mimetypes
import re
import time

from playwright.sync_api import sync_playwright

SOURCE = Path(__file__).resolve().parents[1] / "src/App.tsx"
USER_ID = "0193e0f2-7e4c-7a85-923a-d04da4082051"
USER = {"id": USER_ID, "uuid": USER_ID, "username": "fixture-admin", "role": 100,
        "status": 1, "quota": 10000000, "used_quota": 0, "group": "default"}

PUBLIC = ("/", "/models", "/tools", "/status", "/about", "/login", "/register", "/reset", "/user/reset")
PROTECTED = (
    "/dashboard", "/tokens", "/tokens/add", "/tokens/edit/:id", "/logs",
    "/users", "/users/add", "/users/edit/:id", "/users/edit",
    "/channels", "/channels/add", "/channels/edit/:id",
    "/mcps", "/mcps/add", "/mcps/edit/:id",
    "/redemptions", "/redemptions/add", "/redemptions/edit/:id",
    "/settings", "/settings/:tab", "/topup", "/chat", "/realtime",
)
CALLBACKS = ("/oauth/github", "/oauth/lark", "/oauth/oidc", "/oauth/wechat")
NAVIGATION = (
    "/models", "/tools", "/status", "/about", "/dashboard", "/tokens", "/logs", "/users",
    "/channels", "/mcps", "/redemptions", "/settings", "/topup", "/chat",
)
READY = """([path, inApp]) => {
    const content = document.querySelector('#main-content > div')?.firstElementChild;
    return location.pathname === path && content && !content.classList.contains('min-h-[50vh]')
        && (!inApp || content !== window.beforeRouteChange);
}"""


@dataclass(frozen=True)
class Case:
    """Case identifies a route, the synthetic session, and the expected final location."""

    path: str
    sign_in: bool = False
    ends_at: str | None = None


def fixtures():
    """fixtures expands the route inventory into concrete deep links and important route guards."""
    source_routes = {f"/{route.strip('/')}" for route in re.findall(r'path="([^"]+)"', SOURCE.read_text())}
    assert source_routes == set(PUBLIC + PROTECTED + CALLBACKS + ("/*",)), (
        "Update the performance cases for the current App.tsx routes", source_routes,
    )
    cases = [Case(path, ends_at="/login" if path == "/user/reset" else None) for path in PUBLIC]
    cases += [Case(path, ends_at="/login") for path in CALLBACKS]
    for path in PROTECTED:
        if path == "/settings/:tab":
            cases += [Case(f"/settings/{tab}", True) for tab in ("personal", "operation", "system", "other")]
        else:
            cases.append(Case(path.replace(":id", USER_ID), True, "/chat" if path == "/realtime" else None))
    cases += [Case("/__not_a_route__"), Case("/tokens?fixture=guest", ends_at="/login"),
              Case("/user/reset?email=fixture%40example.test&token=fixture-reset")]
    return cases


def legacy_fixtures(theme):
    """legacy_fixtures enumerates Air and Berry routes separately; their source is not optimized here."""
    web = SOURCE.parents[2]
    guest = set(PUBLIC + CALLBACKS + ("/404",))
    if theme == "air":
        source = (web / "air/src/App.js").read_text()
        routes = re.findall(r'path="([^"]+)"', source)
        routes = [path if path != "*" else "/__not_a_route__" for path in routes]
    else:
        directory = web / "berry/src/routes"
        routes = []
        for file in ("OtherRoutes.js", "MainRoutes.js"):
            root, *children = re.findall(r"path:\s*'([^']*)'", (directory / file).read_text())
            routes.extend(f"{root.rstrip('/')}/{path.strip('/')}".rstrip("/") or "/" for path in children)
    return [Case(path.replace(":id", USER_ID), path not in guest) for path in routes]


def api_response(path):
    """api_response returns deterministic response envelopes for successful reads with fixture content."""
    arrays = {"/api/models/display", "/api/tools/display", "/api/user/available_models",
              "/api/user/passkey", "/api/option/", "/api/channel/models", "/api/group/",
              "/api/user/topup/stripe/orders", "/api/user/dashboard/users",
              "/api/token/", "/api/user/", "/api/channel/", "/api/redemption/",
              "/api/mcp_servers", "/api/status/channel", "/api/user/tags", "/api/user/groups",
              "/api/log/", "/api/log/self", "/api/log/self/", "/api/log"}
    if path == "/api/status":
        data = {"system_name": "One API audit", "quota_per_unit": 500000}
    elif path == "/api/user/dashboard":
        data = {"logs": []}
    elif path in {"/api/user/self", f"/api/user/{USER_ID}"}:
        data = USER
    elif path in {"/api/about", "/api/home_page_content", "/api/notice"}:
        data = ""
    elif path in arrays or path.endswith("/tools"):
        data = []
    elif path.endswith(USER_ID):
        data = {"id": USER_ID, "uuid": USER_ID, "name": "Fixture", "models": "fixture-model",
                "group": "default", "status": 1, "config": {}, "type": 1}
    else:
        data = []
    return json.dumps({"success": True, "data": data, "total": 0}).encode()


def server_for(build, port, js_delay):
    """server_for creates a localhost fixture that models cold JS latency and disallows state changes."""
    html = (build / "index.html").read_bytes()

    class Handler(BaseHTTPRequestHandler):
        """Handler serves only build assets and fixture responses from a loopback origin."""

        def log_message(self, *_):
            """log_message suppresses transport noise in the performance output."""

        def do_GET(self):
            """do_GET serves the SPA document, its static assets, or a read-only API envelope."""
            path = urlsplit(self.path).path
            file = (build / path.lstrip("/")).resolve()
            if path.startswith("/api/"):
                content_type, cache, body = "application/json", "no-store", api_response(path)
            elif file.is_relative_to(build) and file.is_file():
                content_type, cache, body = (mimetypes.guess_type(file)[0] or "application/octet-stream",
                                             "max-age=604800", file.read_bytes())
                if path.endswith(".js"):
                    time.sleep(js_delay / 1000)
            else:
                content_type, cache, body = "text/html", "no-cache", html
            self.send_response(200)
            self.send_header("Content-Type", content_type)
            self.send_header("Cache-Control", cache)
            self.send_header("Vary", "Accept, Accept-Encoding")
            self.send_header("Content-Length", str(len(body)))
            self.end_headers()
            try:
                self.wfile.write(body)
            except (BrokenPipeError, ConnectionResetError):
                pass

    return ThreadingHTTPServer(("127.0.0.1", port), Handler)


def measure(browser, origin, case, fingerprint, in_app, control, legacy):
    """measure captures cold route mount time, bytes, and stable UI and request semantics."""
    context = browser.new_context(viewport={"width": 1920, "height": 900}, locale="en-US", timezone_id="UTC")
    try:
        script = """localStorage.setItem('i18nextLng', 'en');
            Date.now = () => Date.UTC(2026, 10, 20, 12);"""
        if case.sign_in:
            user_json = json.dumps(USER)
            script += f"""localStorage.setItem('user', JSON.stringify({user_json}));
                localStorage.setItem('auth-storage', JSON.stringify({{
                    state: {{user: {user_json}, token: 'fixture', isAuthenticated: true}}, version: 2
                }}));"""
        if in_app and control:
            script += """const get = document.getElementById.bind(document);
                document.getElementById = id => id === 'one-api-route-assets' ? null : get(id);"""
        context.add_init_script(script)
        page = context.new_page()
        page.set_default_timeout(6000)
        errors, api = [], []
        page.on("pageerror", lambda error: errors.append(str(error)))
        page.on("request", lambda request: api.append((request.method, urlsplit(request.url).path))
                if urlsplit(request.url).path.startswith("/api/") else None)
        expected = case.ends_at or urlsplit(case.path).path
        page.goto(origin + ("/" if in_app else case.path), wait_until="commit", timeout=15000)
        start = 0
        if in_app:
            page.wait_for_function(READY, arg=["/", False], timeout=10000)
            page.wait_for_load_state("networkidle", timeout=10000)
            link = page.locator(f'header nav a[href="{case.path}"]:visible').first
            if link.count() == 0:
                page.get_by_role("button", name="More pages", exact=True).click()
                link = page.get_by_role("menuitem").and_(page.locator(f'a[href="{case.path}"]'))
            api.clear()
            link.hover()
            page.wait_for_timeout(450)
            assert not api, ("hover unexpectedly sent API requests", api)
            start = page.evaluate("""() => {
                window.beforeRouteChange = document.querySelector('#main-content > div')?.firstElementChild;
                return performance.now();
            }""")
            link.click()
        if legacy:
            page.wait_for_function("document.querySelector('#root')?.children.length > 0", timeout=10000)
        else:
            page.wait_for_function(READY, arg=[expected, in_app], timeout=10000)
        timing = page.evaluate("""start => {
            const scripts = performance.getEntriesByType('resource').filter(
                e => e.startTime >= start && new URL(e.name).pathname.endsWith('.js'));
            return {ms: Math.round(performance.now() - start), scripts: scripts.length,
                    bytes: scripts.reduce((sum, e) => sum + e.transferSize, 0)};
        }""", start)
        if fingerprint:
            # SPA transitions do not get a fresh browser load event. Give read-only
            # fixture effects time to finish, then sample the same non-hovered UI.
            page.mouse.move(0, 850)
            page.wait_for_timeout(550)
            page.wait_for_load_state("networkidle", timeout=6000)
            content = page.locator("#root" if legacy else "#main-content")
            if content.count() == 0:
                raise RuntimeError(f"Page lost its main landmark: {errors}")
            timing["ui"] = sha256(content.inner_text().encode()).hexdigest()
            timing["heading"] = content.locator("h1,h2").all_inner_texts()[:3]
            timing["fields"] = content.locator("input, select, textarea, button, [role=tab]").count()
            timing["api"] = sorted(Counter(api).items())
            timing["final"] = urlsplit(page.url).path + ("?" + urlsplit(page.url).query if urlsplit(page.url).query else "")
            timing["errors"] = errors
        return timing
    finally:
        context.close()


def main():
    """main runs paired cold contexts and emits deterministic route-level results."""
    parser = argparse.ArgumentParser(description=__doc__)
    parser.add_argument("--baseline", type=Path, required=True)
    parser.add_argument("--candidate", type=Path, required=True)
    parser.add_argument("--output", type=Path, required=True)
    parser.add_argument("--chromium")
    parser.add_argument("--ports", nargs=2, type=int, default=(0, 0))
    parser.add_argument("--runs", type=int, default=3)
    parser.add_argument("--js-delay-ms", type=int, default=90)
    parser.add_argument("--only", nargs="*")
    parser.add_argument("--theme", choices=("modern", "air", "berry"), default="modern")
    parser.add_argument("--navigation", action="store_true", help="Measure Home → each primary navigation link.")
    args = parser.parse_args()
    legacy = args.theme != "modern"
    all_cases = legacy_fixtures(args.theme) if legacy else fixtures()
    if args.navigation:
        assert not legacy, "Intent comparison is only enabled for Modern"
        all_cases = [case for case in all_cases if case.path in NAVIGATION]
    cases = [case for case in all_cases if not args.only or case.path in args.only]
    assert cases and args.runs > 0, "Select at least one known route and a positive run count"
    with sync_playwright() as playwright:
        browser = playwright.chromium.launch(executable_path=args.chromium, args=[
            "--no-sandbox", "--host-resolver-rules=MAP * ~NOTFOUND, EXCLUDE 127.0.0.1",
        ])
        servers = [server_for(build.resolve(), port, args.js_delay_ms)
                   for build, port in zip((args.baseline, args.candidate), args.ports, strict=True)]
        threads = [Thread(target=server.serve_forever, daemon=True) for server in servers]
        for thread in threads:
            thread.start()
        origins = [f"http://127.0.0.1:{server.server_port}" for server in servers]
        results = []
        try:
            for case in cases:
                row = {"path": case.path, "role": "admin fixture" if case.sign_in else "guest"}
                try:
                    samples = [[], []]
                    for run in range(args.runs):
                        for mode in (range(2) if run % 2 == 0 else (1, 0)):
                            samples[mode].append(measure(
                                browser, origins[mode], case, fingerprint=run == 0,
                                in_app=args.navigation, control=mode == 0, legacy=legacy))
                    row.update({label: [sample["ms"] for sample in group]
                                for label, group in zip(("baseline_ms", "candidate_ms"), samples, strict=True)})
                    row["median_ms"] = [median([sample["ms"] for sample in group]) for group in samples]
                    row["js_requests"] = [group[0]["scripts"] for group in samples]
                    row["js_transfer_bytes"] = [group[0]["bytes"] for group in samples]
                    keys = ("ui", "heading", "fields", "api", "final", "errors")
                    row["behavior_diffs"] = {key: [group[0][key] for group in samples] for key in keys
                                             if samples[0][0][key] != samples[1][0][key]}
                    row["shared_page_errors"] = samples[0][0]["errors"]
                    row["final"] = samples[1][0]["final"]
                    row["headings"] = samples[1][0]["heading"]
                except Exception as error:
                    row["fixture_failure"] = str(error)
                results.append(row)
                print(json.dumps(row), flush=True)
        finally:
            browser.close()
            for server, thread in zip(servers, threads, strict=True):
                server.shutdown()
                thread.join()
                server.server_close()
        args.output.write_text(json.dumps({"chromium": browser.version, "js_delay_ms": args.js_delay_ms,
                                          "samples": args.runs, "routes": results}, indent=2) + "\n")
        assert not any(row.get("behavior_diffs") or row.get("fixture_failure") or row.get("shared_page_errors")
                       for row in results), "Review the page-level fixture failures or differences"


if __name__ == "__main__":
    main()
