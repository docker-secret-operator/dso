# HTTPS and reverse-proxy qualification (2026-11-23)

**Status: PARTIALLY QUALIFIED: one proxy product (nginx), loopback only.** This records what was actually run against
real processes: the DSO agent built from this working tree and a real nginx 1.28.3 doing TLS termination. It is
evidence for those topologies only. It is **not** a production deployment qualification, and DSO remains not
production-qualified (OD-X13 hold unchanged).

## Environment and method
* DSO: `dso agent` built from the uncommitted working tree on feature/m4-development (HEAD 875110a), run as an
  unprivileged user, one instance per scenario, `--api-addr 127.0.0.1:8481` unless stated.
* Proxy: nginx 1.28.3 (Ubuntu), unprivileged, own prefix, TLS 1.2/1.3, throwaway self-signed certificate with an
  `IP:127.0.0.1` SAN. Clients used `curl --cacert <that certificate>`, so the handshake and the IP-SAN match were really
  verified (no `-k`). The browser run used Chrome with `ignoreHTTPSErrors` because the test CA is not in the browser store.
* Distinct client addresses came from `curl --interface 127.0.0.2` / `127.0.0.3` (Linux loopback aliases), so the proxy
  and DSO saw genuinely different TCP peers.
* Proxy settings under test: `proxy_set_header X-Forwarded-For $proxy_add_x_forwarded_for` (appends the real peer),
  `X-Forwarded-Proto $scheme`, `Host $http_host`. A further server block rewrites `Host` to the upstream address.
* Topologies: TLS proxy :8443 -> DSO; TLS proxy :8447 -> plain proxy :8448 -> DSO (two hops); Host-rewriting TLS
  proxy :8449 -> DSO. The configuration files and driver scripts were kept in a temporary scratchpad directory.
* Side effect to know about: the test agents ran with the default state directory, so their test logins, failures,
  throttle events and revocations were appended to the machine's durable audit file `/var/lib/dso/state/audit.jsonl`
  (the chain stays valid; it is simply no longer free of test events).

## Results (S1-S4: driver script; S5 and B: separate runs)
| ID | Test | Expected | Actual | Verdict |
|---|---|---|---|---|
| S1.1 | TLS handshake to nginx verifies against the test CA (IP SAN) | 200 | 200 | PASS |
| S1.2 | browser-style login (Origin = proxy URL) through TLS proxy | 200 | 200 | PASS |
| S1.3 | cookie_secure=auto on a LOOPBACK listener behind TLS | Secure NOT set (decided at startup from bind address); HttpOnly, SameSite=Strict | {'Secure': False, 'HttpOnly': True, 'SameSite': 'Strict'} | PASS |
| S1.4 | HSTS emitted when a trusted proxy reports X-Forwarded-Proto: https | present | ['max-age=31536000'] | PASS |
| S1.5 | session client_ip is the real client behind the trusted proxy | 127.0.0.2 | 127.0.0.2 | PASS |
| S1.6 | client-supplied X-Forwarded-For: 6.6.6.6 through the proxy (proxy appends the real peer) | client_ip 127.0.0.2, never 6.6.6.6 | 127.0.0.2 | PASS |
| S1.7 | client-supplied X-Forwarded-Proto: http through the proxy (proxy overwrites with $scheme) | HSTS still present | ['max-age=31536000'] | PASS |
| S1.8 | UNTRUSTED peer (127.0.0.2, direct to DSO) sending spoofed XFF 6.6.6.6 + XFP https | spoof ignored: client_ip 127.0.0.2 | 127.0.0.2 | PASS |
| S1.9 | untrusted peer claiming X-Forwarded-Proto: https | no HSTS | None | PASS |
| S1.10 | two-hop chain (TLS proxy -> plain proxy -> DSO), both hops 127.0.0.1 | client_ip 127.0.0.2 | 127.0.0.2 | PASS |
| S1.11 | proxy that rewrites Host to the upstream address, browser Origin = proxy URL | 403 cross-origin rejected (needs webui.allowed_origins) | 403 | PASS |
| S1.12 | login with a foreign Origin | 403 | 403 | PASS |
| S1.13 | non-browser login (no Origin) through the Host-rewriting proxy | 200 (CSRF defence concerns browsers) | 200 | PASS |
| S1.14 | /api/auth/policy reports the cookie decision the server actually made | cookie_secure=false | False | PASS |
| S1.15 | login throttling per REAL client behind a trusted proxy: 6 bad logins from 127.0.0.2 | 401 x5 then 429 | [401, 401, 401, 401, 401, 429] | PASS |
| S1.16 | after 127.0.0.2 is throttled: a different real client (127.0.0.3) and the throttled one | 127.0.0.3 -> 200, 127.0.0.2 -> 429 | 127.0.0.3->200, 127.0.0.2->429 | PASS |
| S2.1 | no webui.trusted_proxies: client address seen behind the proxy | proxy address 127.0.0.1 (forwarded headers ignored) | 127.0.0.1 | PASS |
| S2.2 | no webui.trusted_proxies: HSTS despite X-Forwarded-Proto: https | absent | None | PASS |
| S2.3 | no trusted_proxies: failures from ONE client lock out EVERY client behind the proxy (documented hazard) | 401 x5, 429, then 127.0.0.3 -> 429 | [401, 401, 401, 401, 401, 429], 127.0.0.3->429 | PASS |
| S3.1 | cookie_secure=always via the TLS proxy | Secure set | {'Secure': True, 'HttpOnly': True, 'SameSite': 'Strict'} | PASS |
| S3.2 | cookie_secure=always, login over PLAIN HTTP directly to DSO | login accepted but cookie marked Secure (a browser on a non-loopback origin will not keep it) | 200 {'Secure': True, 'HttpOnly': True, 'SameSite': 'Strict'} | PASS |
| S4.1 | cookie_secure=never even over TLS | Secure NOT set | {'Secure': False, 'HttpOnly': True, 'SameSite': 'Strict'} | PASS |
| S4.2 | /api/auth/policy agrees | cookie_secure=false | False | PASS |
| S5.1 | `cookie_secure=auto` on a public bind (0.0.0.0), login over plain HTTP | Secure set (inferred from the bind address) | Secure=true | PASS |
| S5.2 | startup warning for auto + public bind | logged | logged | PASS |
| S5.3 | policy via bearer token: token configured, fingerprint, no token text | configured + fingerprint only | as expected | PASS |
| S5.4 | non-loopback bind without `DSO_AUTH_TOKEN` | agent refuses to start | refused ("refusing to start REST API on non-loopback address ... without authentication") | PASS |
| B.1 | Real Chrome: UI login through the TLS proxy, then the Access page | works; cookie HttpOnly, SameSite=Strict, Secure=false (auto + loopback); HSTS on the document; no console errors | exactly that | PASS |

## Security findings
1. **`cookie_secure: auto` on a loopback listener behind a TLS-terminating proxy yields a cookie WITHOUT the Secure
   attribute (S1.3, B.1), although every user connection is HTTPS.** The decision is made once at startup from the bind
   address and is not derived from `X-Forwarded-Proto`, even with `webui.trusted_proxies` set. Operators in this
   topology must set `webui.cookie_secure: always`. The Access page reports the real value, and the explanatory
   comment in `internal/server/rest.go` (`resolveCookieSecure`) was corrected in this change. No behaviour changed.
2. **A proxy that rewrites `Host` breaks browser logins with 403 (S1.11)** because the Origin (the proxy URL) no longer
   matches Host. Fix: preserve `Host` (`proxy_set_header Host $http_host`) or list the public origin in
   `webui.allowed_origins`. Non-browser clients (no Origin header) are unaffected (S1.13).
3. **Without `webui.trusted_proxies`, every client behind a proxy shares the proxy's address, so five failed logins
   from one client lock out all clients (S2.3)**, and the client addresses on the Access page are the proxy's (S2.1).
   With it configured, throttling and the displayed address follow the real client (S1.5, S1.15, S1.16).
4. **Forwarded-header spoofing was ineffective in every tested case.** From an untrusted peer X-Forwarded-For and
   X-Forwarded-Proto are ignored (S1.8, S1.9). Through a trusted proxy that appends the real peer, a client-supplied
   X-Forwarded-For does not change the resolved address (S1.6), and a client-supplied X-Forwarded-Proto does not suppress
   HSTS when the proxy overwrites it (S1.7). Trusting `127.0.0.1` means any local process connecting from 127.0.0.1 is
   trusted to set these headers.
5. **There is no built-in TLS listener** (no `ListenAndServeTLS` or `tls.Config` in the server). Direct HTTPS is not a
   supported deployment; TLS requires a proxy. Plain HTTP combined with `cookie_secure: always` (or `auto` on a public bind)
   hands the browser a Secure cookie that a non-loopback http origin will not keep (S3.2, S5.1); the server logs a warning
   for the auto + public case (S5.2).
6. Non-loopback binds require `DSO_AUTH_TOKEN` (S5.4): the intended fail-closed behaviour.

No defect that needed a code change was found. Findings 1-3 are configuration hazards recorded here.

## NOT RUN (no suitable environment, or out of scope here). Do not read these as passed.
* **Direct HTTPS** (item 1 of the brief): not supported, see finding 5.
* Any proxy other than nginx (Traefik, Caddy, HAProxy, Apache, cloud load balancers).
* Non-loopback network paths: a real LAN/WAN client, a real DNS name, a publicly trusted certificate, an HTTP-to-HTTPS redirect.
* A browser discarding a Secure cookie on a non-loopback plain-HTTP origin (verified only at the header level; Chrome and
  curl treat loopback as potentially trustworthy, so it cannot be demonstrated on this host).
* WebSocket (`/api/events/ws`) through the proxy (needs `Upgrade`/`Connection` forwarding that was not configured).
* IPv6 client chains through proxies, proxies in different subnets, very long forwarded-for chains.
* TLS hardening of the proxy itself (cipher policy, certificate rotation, HSTS preload), which DSO does not control.
* Behaviour under proxy-side buffering, timeouts and load.

## Exact qualification status
| Item | Status |
|---|---|
| Header spoofing and untrusted-peer behaviour (nginx, loopback) | Tested, passed |
| Trusted single-proxy and two-hop chain (nginx, IPv4 loopback) | Tested, passed |
| Login throttling behind a proxy, with and without trusted_proxies | Tested, behaviour as documented |
| Cookie Secure behaviour: auto/always/never, loopback and public bind | Tested; configuration hazard in finding 1 |
| Real-browser login through a TLS proxy | Tested (Chrome, self-signed CA) |
| Direct HTTPS | Not supported |
| Other proxies, real networks, WebSocket, IPv6 | NOT RUN |
| Production deployment qualification | **NOT QUALIFIED** |
