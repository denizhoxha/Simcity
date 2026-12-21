# shellcheck shell=bash
# Shared helpers for the release scripts. Source it; do not run it.
#
# Every release is built from a fresh checkout of one commit (by default
# origin/main), in a temporary folder, so the result does not depend on the
# state of the caller's working copy.

set -euo pipefail

REPO="${CORRIDOR_REPO:-denizhoxha/Simcity}"

die() { echo "release: $*" >&2; exit 1; }
say() { echo "release: $*"; }

need() {
	for tool in "$@"; do
		command -v "$tool" >/dev/null 2>&1 || die "missing tool: $tool"
	done
}

# check_version VERSION: X.Y.Z, digits only.
check_version() {
	[[ "$1" =~ ^[0-9]+\.[0-9]+\.[0-9]+$ ]] || die "version must look like 1.2.3 (got '$1')"
}

# check_tag_free TAG: refuse to overwrite a published release.
check_tag_free() {
	if gh release view "$1" --repo "$REPO" >/dev/null 2>&1; then
		die "release $1 already exists; pick a new version"
	fi
}

# resolve_commit: the commit to release, from CORRIDOR_REF (default
# origin/main), after fetching.
resolve_commit() {
	local ref="${CORRIDOR_REF:-origin/main}"
	git fetch -q origin
	git rev-parse --verify "$ref^{commit}" 2>/dev/null || die "unknown ref $ref"
}

# checkout COMMIT DIR: a detached worktree of COMMIT at DIR. The
# repository root is remembered so cleanup works from any folder.
checkout() {
	REPO_ROOT="$(git rev-parse --show-toplevel)"
	git worktree add -q --detach "$2" "$1"
}

# cleanup_checkout DIR: remove the worktree made by checkout.
cleanup_checkout() {
	[ -n "${REPO_ROOT:-}" ] || return 0
	git -C "$REPO_ROOT" worktree remove --force "$1" >/dev/null 2>&1 || true
	git -C "$REPO_ROOT" worktree prune >/dev/null 2>&1 || true
}

# signing_identity: the Developer ID Application identity to sign with.
# CORRIDOR_SIGN_ID wins; otherwise the first one in the keychain. Empty
# when there is none.
signing_identity() {
	if [ -n "${CORRIDOR_SIGN_ID:-}" ]; then
		echo "$CORRIDOR_SIGN_ID"
		return
	fi
	security find-identity -v -p codesigning 2>/dev/null |
		sed -n 's/.*"\(Developer ID Application: [^"]*\)".*/\1/p' | head -1
}

# notary_profile: the notarytool keychain profile (see RELEASING.md).
notary_profile() {
	echo "${CORRIDOR_NOTARY_PROFILE:-corridor-notary}"
}

# has_notary_profile: whether the profile exists in the keychain.
has_notary_profile() {
	xcrun notarytool history --keychain-profile "$(notary_profile)" >/dev/null 2>&1
}

# shellcheck disable=SC2034 # SIGN_ID and NOTARIZE are read by the release scripts
# require_signing: production releases are signed and notarized unless
# CORRIDOR_ALLOW_UNSIGNED=1 says otherwise.
require_signing() {
	if [ "${CORRIDOR_ALLOW_UNSIGNED:-0}" = "1" ]; then
		SIGN_ID=""
		NOTARIZE=0
		say "CORRIDOR_ALLOW_UNSIGNED=1: ad-hoc signature, no notarization"
		return
	fi
	SIGN_ID="$(signing_identity)"
	[ -n "$SIGN_ID" ] || die "no 'Developer ID Application' identity in the keychain (see RELEASING.md), or set CORRIDOR_ALLOW_UNSIGNED=1"
	has_notary_profile || die "notarytool profile '$(notary_profile)' not found (see RELEASING.md), or set CORRIDOR_ALLOW_UNSIGNED=1"
	NOTARIZE=1
	say "signing as: $SIGN_ID"
	say "notarizing with profile: $(notary_profile)"
}

# notarize FILE: submit a zip or dmg and wait for Apple's verdict.
notarize() {
	say "notarizing $(basename "$1") (this takes a few minutes)"
	local out
	out="$(xcrun notarytool submit "$1" --keychain-profile "$(notary_profile)" --wait --timeout 30m 2>&1)" || true
	echo "$out"
	grep -q "status: Accepted" <<<"$out" || die "notarization of $(basename "$1") was not accepted (see: xcrun notarytool log <id> --keychain-profile $(notary_profile))"
}

# publish TAG TITLE NOTES_FILE LATEST COMMIT FILE...: create the GitHub release
# (unless CORRIDOR_DRY_RUN=1), then download the assets again and check
# them against SHA256SUMS.txt.
publish() {
	local tag="$1" title="$2" notes="$3" latest="$4" commit="$5"
	shift 5
	if [ "${CORRIDOR_DRY_RUN:-0}" = "1" ]; then
		say "dry run: not publishing $tag; assets are in $(dirname "$1")"
		return
	fi
	gh release create "$tag" --repo "$REPO" --target "$commit" --title "$title" \
		--notes-file "$notes" --latest="$latest" "$@"
	local check
	check="$(mktemp -d)"
	gh release download "$tag" --repo "$REPO" -D "$check"
	(cd "$check" && shasum -a 256 -c SHA256SUMS.txt) || die "downloaded assets of $tag do not match SHA256SUMS.txt"
	say "published https://github.com/$REPO/releases/tag/$tag"
}
