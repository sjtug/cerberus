# Cerberus

<center>
   <img width=256 src="./web/img/mascot-puzzle.png" alt="A smiling chibi dark-skinned anthro jackal with brown hair and tall ears looking victorious with a thumbs-up" />
</center>

Cerberus guards the gates of open source infrastructure using a [HashWX](https://github.com/tevador/hashwx) PoW challenge to protect them from unwanted traffic. It provides a Caddy handler that can be applied to existing Caddy servers.

This project started as a Caddy port of [Anubis](https://github.com/TecharoHQ/anubis/) and is now a standalone project. While Anubis focuses on protecting websites from AI scrapers, Cerberus serves a different purpose: it's designed as a last line of defense to protect volunteer-run open source infrastructure from abusive traffic. We would do whatever it takes to stop them, even if it means sacrificing a few innocent cats.

For now, the project is still mostly a re-implementation of Anubis, but it's actively developed, and will eventually employ more aggressive techniques. You can check the [Roadmap](#roadmap) section for more details.

## Usage

### Official Pre-built Binaries

> Sometimes the official binaries are not up to date. In that case please build from source.

1. Install Caddy with the plugin:
   ```bash
   caddy add-package github.com/sjtug/cerberus
   ```
2. Add the handler directive to your Caddyfile. Refer to the [Caddyfile](Caddyfile) for an example configuration.

### Build from Source 

Please build against the **dist** branch or a release tag:

```bash
# Build with a specific version
xcaddy build --with github.com/sjtug/cerberus@v1.0.0

# Or build with the latest dist branch
xcaddy build --with github.com/sjtug/cerberus@dist
```

## Comparison with Anubis

- Anubis is a standalone server that can be used with any web server, while Cerberus is a Caddy plugin.
- No builtin anti-AI rules: use caddy matchers instead.
- Highly aggressive challenge policy: users need to solve a challenge for every few requests and new challenges are generated per request. For further details, see the [Aggressive challenge policy](#aggressive-challenge-policy) section.
- Can be set up to block IP subnets if there are too many failed challenge attempts to prevent abuse.
- ~~No custom UI or anime girls.~~ Now with an AI-generated placeholder mascot lol

## Configuration

Check [Caddyfile](Caddyfile) for an example configuration.

### Difficulty

`difficulty` is the number of leading zero bits required in the 64-bit HashWX output, so a challenge takes 2^`difficulty` hashes on average. It defaults to 16 and must be between 1 and 40. With WebAssembly, a modern phone computes roughly 0.8M hashes per second, so `difficulty 18` takes about a third of a second and each extra bit doubles that. Browsers without WebAssembly fall back to a JavaScript implementation that is 15 (Safari) to 55 (Chrome) times slower.

A challenge expires after 5 minutes, so keep `max_difficulty` low enough for slow devices to finish in time. At 20 bits, a phone needs about 1 second on average with WebAssembly, but 20 to 75 seconds without it.

> [!WARNING]
> Versions before the switch to HashWX counted `difficulty` in 2-bit steps of a BLAKE3 hash. Old values mean something entirely different now: `difficulty 14` used to require about 2^28 hashes and now requires 2^14. Pick new values for `difficulty`, `max_difficulty` and anything feeding `difficulty_var` when upgrading.

### Per-Route & Request-Variable Difficulty

- **Global `cerberus` options**:
  - `difficulty <1..40>` — default baseline difficulty (default `16`).
  - `max_difficulty <1..40>` — upper clamp on escalated difficulties (default `20`, or `difficulty` when higher; must be `>= difficulty` and `<= 40`).
- **Per-route `cerberus` middleware options**:
  - `difficulty <1..40>` — explicit per-route difficulty override (can be higher or lower than global `difficulty`).
  - `difficulty_var <var_name>` — optional generic Caddy HTTP request variable name (set by `vars` or any upstream middleware). Exact `int64`-representable integers and canonical decimal strings escalate `max(routeOrGlobal, var)` clamped to `max_difficulty`; absent, non-positive, fractional, overflowing, or malformed values are ignored.
- **Monotone cookies & step-up**: solved JWT cookies carry their verified `"difficulty"` claim (`token.difficulty >= required` passes automatically). Stepping up a valid lower-tier cookie preserves that browser cookie and avoids burning approvals until the stronger proof succeeds.
- **Rolling upgrades**: HashWX challenges are not compatible with the BLAKE3 challenges of v0.6.0 and earlier. Upgrade all nodes sharing a signing key together; challenges in flight during the switch fail and have to be solved again.

### Escalating Difficulty

A solver that answers every challenge is never blocked, so Cerberus makes challenges harder for IP blocks that solve many of them. Once an IP block has solved `escalate_after` challenges (default `2048`), its new challenges need one more bit, and another one for each further doubling, up to `max_difficulty`. The count halves every hour.

- The default leaves an IP block alone up to roughly 1,400 solves, or 11,000 protected requests, per hour. Raise it if many users share an IP block, for example behind a large NAT or with a short `prefix_cfg`.
- Escalation only affects new challenges. Approvals already earned stay valid.
- `max_difficulty` limits the effect: with the default range of 16 to 20 bits, a dedicated solver gets 16 times fewer solves.
- `escalate_after off` disables it.

### Requests per Approval

`access_per_approval` can be set globally and per `cerberus` route. Each request spends 1/`access_per_approval` of an approval, so one approval allows 8 requests on a route with `access_per_approval 8`, 2 on a route with `access_per_approval 2`, or a mix of both. Keep it at 8 or more on routes where clients use parallel or resumable downloads.

### Site requirements

- **Serve over HTTPS.** Safari 27 disables JIT compilation on plain `http://` pages, which makes solving many times slower.
- **Allow WebAssembly and blob workers.** If your site sends a Content Security Policy, the challenge page needs `script-src 'self' 'wasm-unsafe-eval'; worker-src blob:` (plus the `asset_url` origin, if set). Without `'wasm-unsafe-eval'`, browsers use the much slower JavaScript fallback.

## Roadmap

- [x] More frequent challenges (each solution only grants a few accesses)
- [x] More frequent challenge rotation (per week -> per request)
- [x] Configurable challenge difficulty for each route
- [x] "block_only" mode to serve as a blocklist even a route is not protected by PoW challenge
- [x] ~~RandomX PoW~~ unacceptably slow. ~~Use blake3 (wasm) instead.~~ Use HashWX, which is far more GPU-resistant.
- [x] I18n
- [ ] Non-AI mascot

## Aggressive challenge policy

This is the first divergence from Anubis. Now, we require a user to repeat the challenge every few accesses. This is to ensure that we waste an attacker's computational resources to the extent that it becomes non-sustainable for the attacker to perform the attack.

This will surely slow down legitimate users, but we believe that this is a necessary evil to protect our infrastructure. After all, a slow down is better than a complete outage.

## Development

You need to first generate necessary go files before developing:
```bash
$ devenv tasks run go:codegen
```

If you modified any web asset, you need to run the following command to build the dist files:
```bash
$ devenv tasks run dist:build
```

Please run tests and lints before submitting a PR:
```bash
$ direnv test # or go test
$ devenv tasks run go:lint
```

## Build Pipeline

This repository uses a two-branch strategy:

- **master branch**: Contains source code only (no generated artifacts)
- **dist branch**: Contains both source code and all generated artifacts

### Release Process

To create a release:

1. Update the `Version` constant in `core/const.go`.
2. Go to "Actions" → "Build and Update Dist Branch" → "Run workflow".
3. Enter the version tag (e.g., "v1.0.0") and run the workflow.

## License

Cerberus is licensed under the MIT License; see [LICENSE.md](LICENSE.md). Parts derived from Anubis are covered by [LICENSE.anubis.md](LICENSE.anubis.md).

Cerberus uses [HashWX](https://github.com/tevador/hashwx) (Copyright (c) 2020-2026 tevador), licensed under the [GNU LGPL v3.0 or later](https://www.gnu.org/licenses/lgpl-3.0.html). Its WebAssembly build and wasm2js fallback are embedded in the Go module and served to browsers; the build is defined in [nix/hashwx.nix](nix/hashwx.nix), and the dist branch ships the license texts and a notice under `internal/hashwx/dist`. If you redistribute a Caddy binary built with Cerberus, include those files with it.
