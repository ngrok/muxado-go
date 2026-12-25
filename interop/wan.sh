#!/bin/sh
# Measures the working tree against the base version over an emulated WAN:
# TLS over real kernel TCP, inside a network namespace whose loopback is
# shaped with netem. Linux only, needs sudo for the namespace.
#
#   ./wan.sh [netem options]        default: delay 25ms rate 50mbit
#
# The delay applies in each direction, so the default is a 50ms round trip.
# Segmentation offload is switched off and the MTU set to 1500 so that the
# packet counts are those of a real path. Results are printed and written to
# wan.json. Run ./run.sh first: it puts the base version in place.
set -eu
cd "$(dirname "$0")"

if [ $# -eq 0 ]; then
	set -- delay 25ms rate 50mbit
fi
ns=muxado-wan-$$

go test -c -o wan.test .

sudo ip netns add "$ns"
# leave wan.json owned by the caller, also when the test fails
trap 'sudo ip netns del "$ns"; [ ! -e wan.json ] || sudo chown "$(id -u):$(id -g)" wan.json' EXIT
# the netem options go in as arguments, not as part of the script
sudo ip netns exec "$ns" sh -ec '
	ip link set lo up
	ip link set lo mtu 1500
	ip link set dev lo gso_max_segs 1
	ip link set dev lo gso_max_size 1500
	tc qdisc replace dev lo root netem "$@" limit 2000
' wan-setup "$@"
sudo ip netns exec "$ns" env WAN_OUT="$PWD/wan.json" \
	./wan.test -test.run 'TestWAN$' -test.v -test.timeout 1h
