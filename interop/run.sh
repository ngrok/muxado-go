#!/bin/sh
# Runs the interoperability tests between the working tree and a released
# version of muxado, in every combination of client and server.
#
#   ./run.sh [base] [go test flags...]
#   ./run.sh v2.0.0 -run TestEcho
#   ./run.sh -run TestHeartbeat     # flags alone keep the default base
#
# base is a tag or a full commit hash and defaults to v2.1.0; bump the
# default when a new release ships. The base is exported from git into ./old
# under another module path, so that both versions can be linked into one
# test binary, which also means two runs can't share a checkout at once. If
# the base is not in the local clone (a shallow CI checkout, for example), it
# is fetched from origin.
set -eu
cd "$(dirname "$0")"

base=v2.1.0
case ${1-} in
"" | -*) ;;
*)
	base=$1
	shift
	;;
esac

if ! git -C .. rev-parse --quiet --verify "$base^{commit}" >/dev/null; then
	# deepen only a checkout that is shallow already
	depth=
	if [ "$(git -C .. rev-parse --is-shallow-repository)" = true ]; then
		depth=--depth=1
	fi
	if git -C .. ls-remote --exit-code --tags origin "refs/tags/$base" >/dev/null 2>&1; then
		ref="refs/tags/$base:refs/tags/$base"
	else
		ref=$base
	fi
	if ! git -C .. fetch --quiet --no-tags $depth origin "$ref"; then
		echo "interop: couldn't fetch $base from origin, and it isn't in this clone;" >&2
		echo "fetch it from ngrok/muxado-go first (git fetch <remote> tag $base)" >&2
		exit 1
	fi
fi
commit=$(git -C .. rev-parse "$base^{commit}")
echo "interop: working tree against $base ($commit)"

rm -rf old
mkdir old
git -C .. archive "$commit" | tar -x -C old
rm -rf old/interop old/benchmarks
find old -name '*_test.go' -delete
# -i.orig rather than -i: BSD and GNU sed disagree on a bare -i
find old \( -name '*.go' -o -name go.mod \) -exec \
	sed -i.orig 's|golang.ngrok.com/muxado/v2|example.com/muxadoold|g' {} +
find old -name '*.orig' -delete

go vet .
go test -count=1 "$@" .
