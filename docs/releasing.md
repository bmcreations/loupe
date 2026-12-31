# Releasing

A tag starting `v` and a version number (`v0.2.0`) runs
`.github/workflows/release.yml` on macOS (`macos-15`). The job builds the
universal `loupe-apksim-capture.dylib` and `loupe-apksim-enc` helpers
automatically (`make apksim SIGN_ID=`), then runs GoReleaser
(`.goreleaser.yaml`). GoReleaser checks both helpers (`make verify-apksim`),
builds `loupe` for macOS and Linux on arm64 and amd64 with `CGO_ENABLED=0`,
stamps `loupe version` from the tag, packages the helpers beside `loupe` in
the macOS tarballs and Homebrew formula, attaches the archives and
`checksums.txt` to a GitHub release, and commits the updated `loupe.rb`
to [bmcreations/homebrew-tap](https://github.com/bmcreations/homebrew-tap).

```sh
git tag v0.2.0 && git push origin v0.2.0
```

The tap push needs the `HOMEBREW_TAP_TOKEN` repository secret: a token
with contents write on `bmcreations/homebrew-tap`, the same one trace's
release uses. `v1` is the GitHub Action's moving tag and does not match
the workflow's pattern.

The `vsix` job attaches the VS Code extension and its SHA-256 checksum
to the GitHub release. For a stable tag such as `v0.19.0`, it also publishes
that VSIX to Visual Studio Marketplace through GitHub Actions OIDC.
The Marketplace trust policy names `bmcreations/loupe` and `release.yml`.

Until the publisher signs the Open VSX agreement, leave the `OVSX_PAT`
repository secret unset. The job logs a notice and skips Open VSX.
Adding the token enables Open VSX on subsequent stable tags. A failed
publish then fails the job. To publish a skipped version later, use
the VSIX and checksum from that GitHub release.

Try a release without publishing it on macOS. Run `make apksim` first so
GoReleaser can verify and pack the helpers from `.build/` (the tag workflow
runs `make apksim SIGN_ID=` automatically):

```sh
make apksim
HOMEBREW_TAP_TOKEN=x goreleaser release --snapshot --clean --skip=publish
```

`dist/homebrew/loupe.rb` is the formula it would push.

**simcap is not released here.** Its formula in the tap is head-only
(`brew install --HEAD bmcreations/tap/simcap`) and builds with the
user's Xcode, because it links private frameworks from that Xcode
install and a prebuilt binary would break with the next Xcode. The
formula builds it ad hoc; physical iPhones need it signed by a team
(`make simcap TEAM=<team id>` from a checkout).

The formula is generated with GoReleaser's `brews`, which it marks
deprecated in favor of casks. A cask cannot declare a `brew services`
block, so loupe stays a formula.
