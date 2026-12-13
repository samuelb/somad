# Architecture Decision Records

One file per decision, numbered in the order they were written down, not
the order they were made. Each record states the context, the decision,
its consequences, and any alternative that was considered and rejected.
Rejected ideas get a record too, so they are not proposed again without
new information.

Read these before changing the architecture, the wire protocol, the
security model, the audio pipeline, or the release process. When you make
a decision that future work must respect, or reverse one recorded here,
add a record or mark the old one superseded in the same commit. Use
`0000-template.md`.

| ADR | Title | Status |
|-----|-------|--------|
| [0001](0001-playback-in-a-background-daemon.md) | Playback runs in a background daemon, shipped in one binary | Accepted |
| [0002](0002-newline-delimited-json-with-full-snapshots.md) | Newline-delimited JSON with full-state snapshots and an exact protocol version | Accepted (amended) |
| [0003](0003-tui-holds-no-playback-state.md) | The TUI holds no playback state of its own | Accepted (amended) |
| [0004](0004-single-daemon-instance-and-detached-spawn.md) | One daemon instance via a lock file; clients spawn it detached | Accepted (amended) |
| [0005](0005-daemon-runs-until-stopped.md) | The daemon runs until stopped explicitly | Accepted (supersedes the two-minute default from 95fb723) |
| [0006](0006-version-skew-restart-only-when-playback-is-interrupted.md) | Restart a version-skewed daemon only at moments that already interrupt playback | Accepted (amended) |
| [0007](0007-unix-socket-trusted-by-permissions-tcp-requires-tls-and-psk.md) | The Unix socket is authorized by file permissions; non-loopback TCP requires TLS and a PSK | Accepted (amended) |
| [0008](0008-psk-challenge-response.md) | PSK authentication is an HMAC challenge-response; the client always authenticates when a key is configured | Accepted (amended) |
| [0009](0009-tls-1-3-only-with-a-long-lived-self-signed-certificate.md) | TLS 1.3 only, with an auto-generated long-lived self-signed certificate and three trust modes | Accepted (amended) |
| [0010](0010-outbound-http-restricted-to-somafm.md) | All outbound HTTP goes through a SomaFM host allowlist, with redirects re-validated and bodies capped | Accepted (amended) |
| [0011](0011-strict-config-file-supplies-flag-defaults.md) | The config file is strict, supplies flag defaults, and ships fully commented out | Accepted |
| [0012](0012-persisted-state-atomic-writes-and-corrupt-file-quarantine.md) | Persisted state uses atomic writes, quarantines corrupt files, and orders saves by sequence | Accepted |
| [0013](0013-stream-resilience-jitter-buffer-watchdog-reconnect-forever.md) | Stream resilience: jitter buffer, stall watchdog, clean EOF is an error, reconnect forever | Accepted (amended) |
| [0014](0014-session-owned-playback-with-generation-counters.md) | One goroutine owns each playback session; the newest Play or Stop always wins | Accepted |
| [0015](0015-icy-metadata-demuxed-from-the-playback-connection.md) | Track titles are demuxed from the playback connection, not fetched separately | Accepted |
| [0016](0016-stream-format-selection-aac-where-decodable-mp3-otherwise.md) | Prefer AAC where the platform decodes it, MP3 elsewhere, at the configured quality; no Linux AAC decoder | Accepted (amended) |
| [0017](0017-go-mp3-directly-and-release-the-audio-device-when-idle.md) | Decode MP3 with go-mp3 directly, and suspend the audio device when idle | Accepted (amended) |
| [0018](0018-per-connection-backpressure-and-latest-wins-events.md) | Per-connection request cap and latest-wins event delivery | Accepted (amended) |
| [0019](0019-mpris-and-tray-live-in-the-daemon.md) | MPRIS and the system tray live in the daemon process | Accepted |
| [0020](0020-adaptive-palette-following-somafm-no-theming.md) | The palette follows somafm.com and adapts to light and dark terminals; no user theming | Accepted |
| [0021](0021-side-effect-free-completion-and-json-output.md) | Shell completion is cache-only and side-effect free; scripting uses `--json` | Accepted (amended) |
| [0022](0022-trunk-based-development-conventional-commits-git-cliff.md) | Trunk-based development, Conventional Commits, and git-cliff-driven releases | Accepted (amended) |
| [0023](0023-vendored-dependencies.md) | Dependencies are vendored | Accepted |
| [0024](0024-packaging-nfpm-vcs-pkgbuild-universal-macos-binary.md) | Package with nfpm, keep the PKGBUILD as a VCS build, ship a universal macOS binary in a plain DMG | Accepted (AUR publishing superseded by 0040) |
| [0025](0025-quality-gates-lint-race-vulncheck-coverage-floor.md) | Quality gates: golangci-lint with gosec, race tests everywhere, govulncheck, a 60 % coverage floor | Accepted |
| [0026](0026-keep-the-channel-list-flat.md) | Keep the channel list flat: no detail pane, no sort options, no render-path micro-optimizations | Rejected (the features); the list stays as it is |
| [0027](0027-release-workflow-supply-chain-hardening.md) | Release workflow supply-chain hardening: SHA-pinned actions, pinned tool versions, checksummed nfpm download, minimal permissions, build provenance | Accepted (amended) |
| [0028](0028-perceptual-volume-curve.md) | Volume is a linear percent on the wire and a cubic curve at the device | Accepted |
| [0029](0029-macos-signing-and-notarization.md) | macOS releases are signed with a Developer ID and notarized when the secrets exist | Accepted |
| [0030](0030-desktop-notifications-are-opt-in-and-live-in-the-daemon.md) | Desktop notifications are opt-in and live in the daemon | Accepted |
| [0031](0031-lastfm-scrobbling-lives-in-the-daemon.md) | Last.fm scrobbling lives in the daemon, opt-in, with the session key kept out of the config file | Accepted (amended) |
| [0032](0032-website-is-a-single-page-zola-site.md) | The website is a single-page Zola site: copy in Markdown and front matter, layout in Tera templates, pinned Zola in CI | Accepted (amended) |
| [0033](0033-tui-cards-tuning-feedback-and-spinners-only-while-waiting.md) | The TUI frames the list with cards, marks a channel tuning in at once, and animates only while waiting | Accepted (amended) |
| [0034](0034-spectrum-visualizer-analyzed-in-the-daemon.md) | The TUI's spectrum visualizer is analyzed in the daemon and drawn into the view's blank cells | Accepted (amended) |
| [0035](0035-website-looks-like-the-tui-with-self-hosted-fonts.md) | The website looks like the TUI, with self-hosted fonts and decoration-only script | Accepted |
| [0036](0036-tui-mouse-hit-tests-the-rendered-layout.md) | The TUI's mouse acts on the list, the volume gauge, and the help bar, hit-tested against View's own layout | Accepted |
| [0037](0037-a-lost-audio-device-ends-the-daemon-process-clients-replace-it.md) | A daemon whose audio device is lost stops and says so; a local client puts a new daemon in its place | Accepted (amended) |
| [0038](0038-a-supervised-daemon-is-restarted-by-its-service-manager.md) | A daemon run by a service manager is restarted through it, not replaced by a spawn | Accepted |
| [0039](0039-macos-now-playing-plays-the-part-of-mpris.md) | On macOS the daemon registers with Now Playing, which does there what MPRIS does on Linux | Accepted |
| [0040](0040-the-release-workflow-publishes-the-aur-package.md) | The release workflow publishes the `somad` AUR package | Accepted |
| [0041](0041-security-scanning-is-configured-in-the-repository.md) | Security scanning is configured in the repository: CodeQL as a workflow, Dependabot in `dependabot.yml` | Accepted (amended) |
