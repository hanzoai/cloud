#!/bin/sh
# make test-guards: whatever is passed to make, a server starts only as devnet or testnet
# with the sandbox, or not at all. Runs a copy of the Makefile against stubs; builds nothing.
set -eu
src=$(cd "$(dirname "$0")/.." && pwd)
make=${MAKE:-make}
for v in SHELL .SHELLFLAGS SANDBOX GUARD LAUNCH WRITE_ENV RUN_ENV ALLOWED QUIET SECRET_NAMES NOKEYS; do
	grep -q "^override $v " "$src/Makefile" "$src/mk/go.mk" || { echo "test-guards: $v is not defined with override" >&2; exit 1; }
done

d=$(mktemp -d)
d=$(cd "$d" && pwd -P)
trap 'rm -rf "$d"' EXIT
trap 'exit 130' INT TERM
mkdir -p "$d/r/mk" "$d/r/manifest/profile" "$d/r/bin"
cp "$src/Makefile" "$src/go.mod" "$d/r/"
cp "$src"/mk/*.mk "$d/r/mk/"
cp "$src/manifest/apps.go" "$d/r/manifest/"
cp "$src/manifest/profile/profile.go" "$d/r/manifest/profile/"
printf 'CLOUD_NETWORK=mainnet\nKUBECONFIG=%s/kc\nSQUARE_ENVIRONMENT=production\n' "$d" >"$d/r/.env"

# The server writes down what it was given. The go stub only puts it in bin/cloud.
printf '#!/bin/sh\nenv >"%s/got"\n' "$d" >"$d/server"
cat >"$d/go" <<STUB
#!/bin/sh
[ "\$1" = build ] || exit 0
while [ \$# -gt 0 ]; do [ "\$1 \${2-}" != "-o bin/cloud" ] || cp "$d/server" "$d/r/bin/cloud"; shift; done
STUB
chmod +x "$d/server" "$d/go"
# up asks for lsof or ss; no case here gets as far as using one.
mkdir "$d/bin"
command -v ss >/dev/null 2>&1 || command -v lsof >/dev/null 2>&1 || { printf '#!/bin/sh\nexit 1\n' >"$d/bin/ss" && chmod +x "$d/bin/ss"; }
PATH="$PATH:$d/bin"

# run MODE ASSIGNMENT NETWORK: make up with the assignment given on the command line,
# through the environment with -e, through MAKEFLAGS, or on the command line with -i.
run() {
	rm -rf "$d/got" "$d/r/.dev"
	base="PATH=$PATH HOME=$d HANZO_API_KEY=k"
	up="up GO=$d/go UP_LISTEN=127.0.0.1:1 UP_ZAP_LISTEN=127.0.0.1:2"
	# shellcheck disable=SC2086 # base and up are lists of words
	case $1 in
	line) env -i $base "$make" -C "$d/r" $up "$2" "NETWORK=$3" ;;
	env) env -i $base "$2" "NETWORK=$3" "$make" -C "$d/r" -e $up ;;
	flags) env -i $base MAKEFLAGS="$2 NETWORK=$3" "$make" -C "$d/r" $up ;;
	ignore) env -i $base "$make" -C "$d/r" -i $up "$2" "NETWORK=$3" ;;
	esac >"$d/log" 2>&1 || true
}

has() { grep -qx "$1" "$d/got"; }
sandboxed() {
	[ -f "$d/got" ] && has CLOUD_NETWORK=devnet && has CLOUD_ENV=local && has SQUARE_ENVIRONMENT=sandbox &&
		has PAYPAL_ENVIRONMENT=sandbox && has KUBECONFIG=/dev/null && has "HOME=$d/r/.dev/home" &&
		! grep -qE '^(KUBERNETES_SERVICE_HOST|KUBERNETES_SERVICE_PORT|HANZO_API_KEY)=' "$d/got"
}

n=0
bad=0
fail() {
	echo "FAIL $*" >&2
	tail -n 3 "$d/log" >&2
	bad=$((bad + 1))
}
for kv in GUARD=: SANDBOX= LAUNCH= SHELL=/usr/bin/true .SHELLFLAGS=-nc RUN_ENV= ALLOWED=: QUIET=: WRITE_ENV=: \
	KUBECONFIG="$d/kc" KUBERNETES_SERVICE_HOST=192.0.2.1; do
	for mode in line env flags; do
		run "$mode" "$kv" mainnet
		n=$((n + 1))
		[ ! -e "$d/got" ] || fail "$mode $kv: a server started for mainnet"
		run "$mode" "$kv" devnet
		n=$((n + 1))
		sandboxed || fail "$mode $kv: devnet did not start in the sandbox"
	done
done
# -i runs past the guard line: the check before exec still refuses.
run ignore GUARD=: mainnet
n=$((n + 1))
{ [ ! -e "$d/got" ] && grep -q 'launch refused' "$d/r/.dev/cloud.log"; } || fail "-i: the check before exec did not refuse mainnet"

[ "$bad" = 0 ] || { echo "test-guards: $bad of $n cases failed" >&2; exit 1; }
echo "test-guards: $n cases passed"
