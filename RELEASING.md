# Releasing

Releases are made by two scripts, so a person or an agent gets the same
result on any Mac set up as below. Never publish by hand.

| What | Command | Tag | Marked latest |
|---|---|---|---|
| Engine | `scripts/release-engine.sh 0.4.1 notes.md` | `v0.4.1` | yes (the app installs the latest engine) |
| macOS app | `scripts/release-app.sh 0.2.1 notes.md` | `app-v0.2.1` | no |

Each script:

1. refuses a version that is already released and a missing notes file;
2. fetches and checks out one commit (`origin/main`, or `CORRIDOR_REF`) in a
   temporary folder, so local changes never leak into a release;
3. builds from that checkout (the engine after `gofmt`, `go vet` and the
   race tests pass);
4. signs with the Developer ID identity and the hardened runtime, submits
   to Apple's notary service and waits for its verdict (the app is also
   stapled and checked with Gatekeeper);
5. writes `SHA256SUMS.txt`, publishes the GitHub release, downloads the
   assets again and checks them against the sums.

Release in this order when both change: the engine first, then the app.

## One-time setup on the releasing Mac

- Go, Xcode (with its Swift toolchain) and the GitHub CLI, signed in with
  push rights to the repository (`gh auth status`).
- **Developer ID Application certificate.** Xcode → Settings → Accounts →
  the team → Manage Certificates → + → Developer ID Application. Only the
  team's account holder can create it. Check with
  `security find-identity -v -p codesigning`.
- **Notary credentials** in the keychain under the profile name
  `corridor-notary`. Create an app-specific password at
  account.apple.com (Sign-In and Security → App-Specific Passwords), then:

  ```bash
  xcrun notarytool store-credentials corridor-notary --apple-id <Apple ID> --team-id <team ID>
  ```

  The password is typed into that prompt and stays in the keychain; it is
  never written to the repository or passed on the command line.

## Options

| Variable | Default | Meaning |
|---|---|---|
| `CORRIDOR_REF` | `origin/main` | commit, branch or tag to release |
| `CORRIDOR_SIGN_ID` | first Developer ID Application identity | signing identity |
| `CORRIDOR_NOTARY_PROFILE` | `corridor-notary` | notarytool keychain profile |
| `CORRIDOR_DRY_RUN` | `0` | `1`: build, sign and notarize, but do not publish |
| `CORRIDOR_ALLOW_UNSIGNED` | `0` | `1`: ad-hoc signature, no notarization (testing only) |
| `CORRIDOR_REPO` | `denizhoxha/Simcity` | GitHub repository |

A rehearsal that needs no certificate:

```bash
CORRIDOR_DRY_RUN=1 CORRIDOR_ALLOW_UNSIGNED=1 scripts/release-engine.sh 0.0.0 notes.md
```

## Release notes

A short Markdown file: what changed for the user, then anything they must
do (for example "needs engine v0.4.0"). No internal labels; see AGENTS.md.
