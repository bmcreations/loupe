# Releasing

A tag starting `v` and a version number (`v0.2.0`) runs
`.github/workflows/release.yml`. GoReleaser (`.goreleaser.yaml`) builds
`loupe` for macOS and Linux on arm64 and amd64 with `CGO_ENABLED=0`,
stamps `loupe version` from the tag, attaches the archives and
`checksums.txt` to a GitHub release, and commits the updated `loupe.rb`
to [bmcreations/homebrew-tap](https://github.com/bmcreations/homebrew-tap).

```sh
git tag v0.2.0 && git push origin v0.2.0
```

The tap push needs the `HOMEBREW_TAP_TOKEN` repository secret: a token
with contents write on `bmcreations/homebrew-tap`, the same one trace's
release uses. `v1` is the GitHub Action's moving tag and does not match
the workflow's pattern.

Try a release without publishing it:

```sh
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

## Loupe.app

Loupe.app (`mac/`) is signed with a Developer ID and notarized, so it is
built on a Mac with the keys, not in CI. After the tag's release workflow
has finished, from a checkout of the tag:

```sh
make mac-release      # Loupe.zip and appcast.xml in mac/build/release
make mac-publish      # adds both to the vX.Y.Z release, checked
```

`mac-release` needs:

- a Developer ID Application identity for team `MAC_TEAM` (2X56L589EV) in
  the login keychain, usable by codesign without a prompt. If it is not,
  the first signing step stops with the `security set-key-partition-list`
  command that fixes it;
- the `loupe-notary` notarytool keychain profile (`MAC_NOTARY_PROFILE`),
  and an unlocked screen, since a locked one makes notarytool report the
  profile missing;
- Sparkle's private EdDSA key in `MAC_ED_KEY_FILE`
  (`~/.config/handset/sparkle-ed-key`). Loupe.app uses Handset's release
  key; `MAC_ED_PUBLIC_KEY` is its public half and goes into every build's
  Info.plist.

The app checks
`https://github.com/bmcreations/loupe/releases/latest/download/appcast.xml`,
so every release's feed has to carry the earlier versions. `mac-release`
starts from the `appcast.xml` of the newest release that has Loupe.zip or
appcast.xml, found with `gh`, or from `MAC_APPCAST=<appcast.xml>` when
given. That release must have both, and they must pass
`scripts/release_pair.py check`. With no such release it stops; pass
`MAC_FIRST_FEED=1` for the first Loupe.app release only.

The check verifies signatures with the `cryptography` package. `make release-venv` installs it, at the versions and wheel hashes
in `scripts/release-requirements.txt`, into `.build/release-venv` from a
`python3` of 3.11 or later (`RELEASE_PYTHON_BASE`); `mac-release`,
`mac-publish` and `make release-test` run it first, and the workflows run
`make release-test`. Without the package the check fails with
`crypto-unavailable` and nothing is uploaded or marked.

Loupe.app sets `SURequireSignedFeed`, so Sparkle refuses an appcast whose
own signature does not verify. `sign_update` signs it by appending a
`<!-- sparkle-signatures: -->` block with an Ed25519 signature over every
byte before the block and a `length:` line counting those bytes. The check
requires that block once, at the end of the file, in exactly the form
`sign_update` writes, with `length:` equal to the bytes it covers and the
signature verifying against `MAC_ED_PUBLIC_KEY`, and reads the items only
from the signed bytes. Sparkle uses the length only in its error messages;
the exact match is this check's rule. A feed without the block fails with
`feed-unsigned`, a block in any other form with `feed-footer-malformed`,
and a feed edited after signing with `feed-length-mismatch` or
`feed-signature-mismatch`. Every check below covers the feed this way:
before an upload, after a copy or upload is read back, and before a release
is marked the latest.

goreleaser publishes the vX.Y.Z release without marking it the latest
(`make_latest: false`). The workflow's `promote` job then marks it, through
`scripts/release-promote.sh`, without a Mac or the signing keys:

- If an earlier release has Loupe.zip and appcast.xml, the job copies the
  newest such pair to this release byte for byte, reads the copy back, and
  checks it: the zip's Info.plist names the feed and `MAC_ED_PUBLIC_KEY`,
  the appcast's own signature verifies, its newest item is the zip's version, its enclosure points at
  `/download/v<that version>/Loupe.zip` with the zip's length and a
  signature that verifies against the public key, and that release still
  has that Loupe.zip. Then it marks this release the latest. The feed is
  unchanged, so the app sees no update, and its enclosure still downloads
  from the release that built it.
- If no release has either file yet, it marks this release the latest
  without them.
- A release with only one of the two, a pair that fails the check, or a
  copy that reads back different stops the job and the latest stays where
  it was. A prerelease, or a tag older than the latest, is left alone.

The job never uploads to another release and never replaces a file
(`gh release upload` without `--clobber`). Everything that reads
`latest/download` moves to the new tag as soon as the job finishes: the
setup action (`action/setup/setup.sh`) and the README's download links
included. It waits for the simcap job, since the setup action reads
simcap's prebuilt archive from there too. Homebrew is not affected, since
the formula names the versioned archive.

For a tag that ships Loupe.app, `mac-publish` (`scripts/release-publish.sh`)
checks the staged pair (the version, feed, key, feed signature, enclosure
URL, length and signature), uploads Loupe.zip and then appcast.xml over the copied pair,
reads both back, checks them again against the release, and marks the
release the latest. It refuses to replace a Loupe.zip of the same version
that differs from the staged one, and a tag older than the latest. Between
the promote job and `mac-publish` the feed serves the previous version.

The app's version is the tag without the `v`, and the loupe inside it is
built from the same tree with the same `main.version`. The app shows
`/api/version` and never compares it. It records the copy its loupe last
started from (CFBundleVersion plus the inode and mtime of
`Contents/Helpers/loupe`). When Sparkle replaces the app, the next launch
sees a different copy and restarts its own login item once, after an
authenticated `/api/claims` reads empty, folded into the restart for a
simcap build if one is due. It never restarts a loupe that Homebrew or a
checkout started.

Sparkle installs only after a fresh authenticated `/api/claims` read comes
back empty. When the user picks Install, the download waits for that read.
When the update is extracted and Sparkle asks to install, one more fresh
read decides: empty installs and relaunches; a device in use, or a read
that fails or is refused, answers Skip. Skip disarms the staged update
(Sparkle's only way to cancel one), and the app offers the update again
once the claims clear. Dismiss on an update Sparkle already holds becomes
Skip. While an update may be staged, an ordinary quit waits for a fresh
read, never a cached one; the menu says why and offers Cancel Quit. Restarting loupe
after an update is a separate gate with its own claims read, described
above. Two races stay open by design: Loupe.app dying between Sparkle
arming its installer and the app's reply, as in a force quit or a crash,
and a claim taken after the last fresh read.

`make mac-app` builds an ad hoc signed copy at `mac/build/Loupe.app`, and
CI builds it on every pull request. It manages nothing until it runs from
/Applications or ~/Applications. Launch behaviour (the login item, notarization, Gatekeeper)
holds only for the signed, notarized build in /Applications.
