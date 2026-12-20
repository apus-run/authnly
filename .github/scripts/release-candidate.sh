#!/usr/bin/env bash
set -euo pipefail

# These module paths have no /vN suffix. Reject non-canonical versions and
# build metadata, which Go strips when resolving a version.
number='(0|[1-9][0-9]*)'
identifier="($number|[0-9A-Za-z-]*[A-Za-z-][0-9A-Za-z-]*)"
semver="^v[01]\\.$number\\.$number(-$identifier(\\.$identifier)*)?$"
if [[ "$GITHUB_REF" != refs/heads/main || ! "$VERSION" =~ $semver ]]; then
  echo "Select main and specify a Go version such as v0.2.2 or v0.3.0-rc.1." >&2
  exit 1
fi

refs=$(git ls-remote --refs origin refs/heads/main "refs/tags/$VERSION" "refs/tags/plugins/grpc/$VERSION")
if [[ "$refs" != "$GITHUB_SHA"$'\t'refs/heads/main ]]; then
  echo 'main moved or a tag already exists. Check the refs and start a new run.' >&2
  exit 1
fi
grep -Fx 'MIT License' LICENSE
cmp LICENSE plugins/grpc/LICENSE

# Go itself calculates the root module checksums. The temporary bare repo
# has no public refs, and only the root module is exempt from the sum DB.
# Changes under plugins/grpc are excluded from the root module archive.
module=github.com/apus-run/authnly
scratch=$(mktemp -d)
git clone --quiet --bare --no-tags --local . "$scratch/root.git"
git -C "$scratch/root.git" tag "$VERSION" "$GITHUB_SHA"
export GOMODCACHE="$scratch/modcache"
export GOPROXY=https://proxy.golang.org GONOPROXY="$module" GONOSUMDB="$module"
export GIT_ALLOW_PROTOCOL=file GIT_CONFIG_COUNT=1
export GIT_CONFIG_KEY_0="url.file://$scratch/root.git.insteadOf" GIT_CONFIG_VALUE_0="https://$module"

cd plugins/grpc
go mod edit -require="$module@$VERSION"
go mod tidy
test "$(go list -m -f '{{.Version}}' "$module")" = "$VERSION"
go mod verify
go mod tidy -diff
patch=$(git diff -- go.mod go.sum | base64 | tr -d '\n')
test -n "$patch"

go build ./...
go vet ./...
go test -race -shuffle=on -count=1 ./...
go run golang.org/x/vuln/cmd/govulncheck@v1.11.0 -scan=symbol -show=verbose ./...
printf 'patch=%s\n' "$patch" >> "$GITHUB_OUTPUT"
