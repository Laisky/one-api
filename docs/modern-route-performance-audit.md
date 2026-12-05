# One API page-load audit: December 4, 2026

This change optimizes **Modern primary-link navigation**, not cold loads or API response times.
It prefetches only bounded, hashed JavaScript assets after intent. It does not mount pages, fetch page data, change route guards, or adjust cache headers.

## How to reproduce

Build the reviewed baseline (`ce0614bc`) and candidate with `yarn build` from `web/modern`.
Run the optional [route audit](../web/modern/scripts/audit-route-performance.py) with local Playwright and Chromium:

```sh
python3 web/modern/scripts/audit-route-performance.py \
  --baseline /path/to/baseline/web/build/modern \
  --candidate web/build/modern --output cold.json
python3 web/modern/scripts/audit-route-performance.py \
  --baseline /path/to/baseline/web/build/modern \
  --candidate web/build/modern --output navigation.json --navigation
```

Chromium 151.0.7922.34, 1920×900, fresh browser context for each observation,
three paired samples per case (five on selected repeats), 90 ms injected per JavaScript
response, and same cache headers and deterministic read-only API responses.
The cold metric is navigation start to mounted route content; the in-app metric is click
to new mounted route content. Neither is LCP, production latency, nor a real-provider
test. JavaScript transfer is the browser's `transferSize` at this observation point
(KiB, not compressed production traffic). Late data fetches are checked separately for
parity. The in-app control disables the baseline hint manifest and pauses for the same
hover time; the resulting transfer difference reflects bytes moved before the click,
not a guarantee of lower total traffic. No third-party or production traffic was needed.

## Modern: primary navigation

All fourteen links in the initial trial kept their route, settled visible content, control count,
and API request methods/counts. Hovering triggered no page API requests.
The median per-link change across the initial run was **67 ms faster**; every route
transferred less JavaScript after the click (~60 KiB median reduction). Not all routes
showed a repeatable timing improvement. The final build enables hints for eleven
destinations. MCP Servers and Top Up stayed on demand because the repeat timing
was effectively flat; Settings stayed on demand because its repeat was slower.
The table reports the trials, not gains for the excluded destinations.

| Home to | Click → mounted content (ms) | After-click JS (KiB) | Five-pair timing repeat | Final rule |
| --- | ---: | ---: | ---: | --- |
| `/models` | 284 → 182 | 121.8 → 40.8 | Not needed | Prefetch |
| `/tools` | 156 → 64 | 9.9 → 0.0 | Not needed | Prefetch |
| `/status` | 247 → 184 | 45.8 → 29.3 | Not needed | Prefetch |
| `/about` | 178 → 60 | 2.9 → 0.0 | Not needed | Prefetch |
| `/dashboard` | 573 → 551 | 457.9 → 387.8 | Not needed | Prefetch |
| `/tokens` | 418 → 387 | 141.7 → 122.3 | Not needed | Prefetch |
| `/logs` | 509 → 427 | 319.4 → 269.0 | Not needed | Prefetch |
| `/users` | 487 → 540 | 274.3 → 122.9 | 511 → 487 | Prefetch |
| `/channels` | 496 → 425 | 172.5 → 142.8 | Not needed | Prefetch |
| `/mcps` | 397 → 406 | 128.2 → 83.4 | 370 → 374 | On demand |
| `/redemptions` | 456 → 367 | 257.9 → 112.3 | Not needed | Prefetch |
| `/settings` | 395 → 403 | 281.8 → 193.4 | 424 → 479 | On demand |
| `/topup` | 364 → 380 | 150.8 → 0.0 | 369 → 364 | On demand |
| `/chat` | 491 → 409 | 1,198.7 → 697.4 | Not needed | Prefetch |

The focused cache qualification also counted **all** post-click JavaScript origin
requests, separately from the manifest subset. In the final Models control/warm
pair, the complete count was **8 → 4** and the hinted subset was **4 → 0**.
Chromium touch emulation, Save-Data, and a speculative HTTP 503 followed by
successful normal navigation also passed. Native iOS Safari was not tested.

## Modern: cold direct loads and behavior

The expanded-manifest trial covers every route declaration, plus settings tabs, valid and invalid reset
links, a protected link as a signed-out user, the realtime alias, and the not-found path.
All 42 cases preserved the final URL, settled visible content and control count, API
methods/counts, and JavaScript error behavior (no uncaught page errors). JavaScript transfer
was unchanged in every cold case. The initial median paired change across routes was
+8.5 ms; the three largest apparent slowdowns were retested below and did not repeat.
Generated HTML grew by 1,157 bytes uncompressed (317 bytes with gzip) versus the
four-link baseline. No cold-load speedup is claimed. We tried an unconditional application
shell preload and did not ship it: the initial Home check showed 694 → 691 ms, not a
material benefit over the existing Vite startup path.

| Route / case | Cold mount (ms) | JS (KiB, unchanged) | Five-pair timing repeat |
| --- | ---: | ---: | ---: |
| `/` | 707 → 716 | 817.9 | — |
| `/models` | 694 → 709 | 938.3 | — |
| `/tools` | 742 → 740 | 826.3 | — |
| `/status` | 718 → 742 | 862.2 | — |
| `/about` | 725 → 756 | 1,848.7 | — |
| `/login` | 686 → 696 | 1,009.3 | — |
| `/register` | 702 → 733 | 961.6 | — |
| `/reset` | 698 → 729 | 952.5 | — |
| `/user/reset` → `/login` | 952 → 920 | 1,012.5 | — |
| `/oauth/github` → `/login` | 1066 → 1099 | 1,011.9 | — |
| `/oauth/lark` → `/login` | 1129 → 1137 | 1,011.9 | — |
| `/oauth/oidc` → `/login` | 1084 → 1000 | 1,011.9 | — |
| `/oauth/wechat` → `/login` | 1067 → 1050 | 1,011.9 | — |
| `/dashboard` | 845 → 874 | 1,273.3 | — |
| `/tokens` | 816 → 873 | 958.1 | — |
| `/tokens/add` | 741 → 713 | 991.4 | — |
| `/tokens/edit/:id` | 801 → 750 | 991.4 | — |
| `/logs` | 865 → 940 | 1,135.8 | 880 → 867 |
| `/users` | 869 → 909 | 1,090.7 | — |
| `/users/add` | 761 → 737 | 1,004.4 | — |
| `/users/edit/:id` | 736 → 742 | 1,004.4 | — |
| `/users/edit` | 716 → 723 | 1,004.4 | — |
| `/channels` | 880 → 847 | 988.9 | — |
| `/channels/add` | 918 → 953 | 1,102.7 | — |
| `/channels/edit/:id` | 824 → 833 | 1,102.7 | — |
| `/mcps` | 732 → 713 | 944.6 | — |
| `/mcps/add` | 754 → 719 | 998.4 | — |
| `/mcps/edit/:id` | 732 → 786 | 998.4 | — |
| `/redemptions` | 752 → 780 | 1,074.3 | — |
| `/redemptions/add` | 701 → 695 | 957.4 | — |
| `/redemptions/edit/:id` | 683 → 684 | 957.4 | — |
| `/settings` | 877 → 932 | 1,098.2 | — |
| `/settings/personal` | 800 → 801 | 1,098.2 | — |
| `/settings/operation` | 964 → 781 | 1,098.2 | — |
| `/settings/system` | 919 → 800 | 1,098.2 | — |
| `/settings/other` | 976 → 803 | 1,098.2 | — |
| `/topup` | 695 → 915 | 967.2 | 696 → 711 |
| `/chat` | 822 → 865 | 2,013.2 | — |
| `/realtime` → `/chat` | 852 → 974 | 2,013.2 | 880 → 879 |
| `/__not_a_route__` | 675 → 686 | 815.3 | — |
| `/tokens?fixture=guest` → `/login` | 717 → 697 | 1,009.3 | — |
| `/user/reset?email=…&token=…` | 686 → 692 | 950.5 | — |

## Legacy themes: audited separately, unchanged in the PR

- **Berry:** Built the unchanged theme and opened all 22 declared routes in a local
  Chromium comparison of the same build. No UI/request/redirect mismatches or
  uncaught errors appeared in the fixtures. Berry already lazy-loads page
  components, so no new hint policy or timing gain is claimed.
- **Air:** Built the current theme and a route-splitting experiment. The one-pair
  Home observation moved 3.69 MB → 2.33 MB of JS at shell mount and 623 → 418 ms,
  but the experiment was **not shipped**. I reproduced the same existing missing
  editor-prop errors on both builds when opening the channel add/edit and user
  edit URLs directly. The Air audit also had a callback-fixture error and a
  Detail snapshot mismatch. Those are not qualified as equivalent or fixed.
  The source and behavior of the shipped Air theme are unchanged.
- `THEME=default` is an alias for Modern, not a fourth implementation.

| Theme | Declared routes visited |
| --- | --- |
| Berry | `/`, `/about`, `/login`, `/register`, `/reset`, `/user/reset`, `/oauth/github`, `/oauth/lark`, `/oauth/oidc`, `/404`, `/panel`, `/panel/dashboard`, `/panel/channel`, `/panel/log`, `/panel/redemption`, `/panel/setting`, `/panel/token`, `/panel/topup`, `/panel/user`, `/panel/profile`, `/panel/models`, `/panel/404` |
| Air | `/`, `/channel`, `/channel/edit/:id`, `/channel/add`, `/token`, `/redemption`, `/user`, `/user/edit/:id`, `/user/edit`, `/user/reset`, `/login`, `/register`, `/reset`, `/oauth/github`, `/setting`, `/topup`, `/log`, `/detail`, `/midjourney`, `/about`, `/models`, `/chat`, `/__not_a_route__` |

## Validation and rollout

The measured production build, browser prefetch qualification, and release-input
contract tests passed locally. The full Modern regression suite previously passed
1,842 tests on the original implementation; the expanded hint manifest does not
change runtime route code. Hosted CI is separate. The existing theme-lockfile
dependency advisories are not bypassed or addressed by performance changes.
The experimental Air code was not included. No deployment or production timing is
part of this result.
