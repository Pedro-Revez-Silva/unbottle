#!/bin/sh
set -eu
export LC_ALL=C

cd "$(dirname "$0")/../.."

api_package=./server/internal/api
most_local_partitions=8
test_timeout=20m

fail() {
	echo "go-test: $*" >&2
	exit 1
}

usage() {
	fail "usage: $0 [all | others | api PARTITION PARTITIONS | split PARTITIONS]"
}

is_count() {
	case $1 in
	'' | *[!0-9]* | 0*) return 1 ;;
	esac
}

list_api_tests() {
	go test -race -list . "$api_package" >"$1/listed"
	grep -E '^(Test|Example|Fuzz)' "$1/listed" | sort -u
}

split_tests() {
	awk -v partitions="$2" '{ print (NR - 1) % partitions + 1, $1 }' "$1"
}

check_split() {
	tests=$1 split=$2 partitions=$3
	unsafe=$(grep -E '[][(){}.^$*+?|\\[:space:]]' "$tests" || true)
	[ -z "$unsafe" ] || fail "a test name is not safe in a -run pattern: $unsafe"
	cut -d' ' -f2 "$split" | sort | cmp -s - "$tests" || fail "the split does not hold every test of $api_package exactly once"
	partition=1
	while [ "$partition" -le "$partitions" ]; do
		grep -q "^$partition " "$split" || fail "partition $partition of $partitions selects no tests"
		partition=$((partition + 1))
	done
}

prepare_split() {
	partitions=$1 work=$2
	list_api_tests "$work" >"$work/tests"
	[ -s "$work/tests" ] || fail "go test -list found no tests in $api_package"
	if [ "$partitions" = local ]; then
		partitions=$(local_partitions "$(wc -l <"$work/tests")")
	fi
	split_tests "$work/tests" "$partitions" >"$work/split"
	check_split "$work/tests" "$work/split" "$partitions"
}

run_pattern() {
	awk -v partition="$2" '$1 == partition { names = names (names == "" ? "" : "|") $2 } END { print "^(" names ")$" }' "$1"
}

run_api_partition() {
	split=$1 partition=$2 partitions=$3 log=$4
	echo "go-test: $api_package partition $partition of $partitions, $(grep -c "^$partition " "$split") tests"
	pattern=$(run_pattern "$split" "$partition") || fail "could not build the -run pattern of partition $partition"
	case $pattern in
	'^()$' | '') fail "partition $partition of $partitions has an empty -run pattern" ;;
	esac
	status=0
	go test -race -timeout "$test_timeout" -run "$pattern" "$api_package" >"$log" 2>&1 || status=$?
	cat "$log"
	[ "$status" -eq 0 ] || return "$status"
	if grep -q 'no tests to run' "$log"; then
		echo "go-test: partition $partition of $partitions ran no tests" >&2
		return 1
	fi
}

run_others() {
	go list -race ./... >"$1/packages"
	api_import=$(go list -race "$api_package")
	grep -vxF "$api_import" "$1/packages" >"$1/others" || fail "found no packages besides $api_package"
	xargs go test -race -timeout "$test_timeout" <"$1/others"
}

vet_and_build() {
	go vet ./...
	go build ./...
}

local_partitions() {
	tests=$1
	cores=$(nproc)
	most=$most_local_partitions
	[ "$cores" -lt "$most" ] && most=$cores
	[ "$tests" -lt "$most" ] && most=$tests
	echo "$most"
}

run_all() {
	work=$1
	prepare_split local "$work"
	run_others "$work" >"$work/others.out" 2>&1 &
	pids=$!
	partition=1
	while [ "$partition" -le "$partitions" ]; do
		run_api_partition "$work/split" "$partition" "$partitions" "$work/api-$partition.log" >"$work/api-$partition.out" 2>&1 &
		pids="$pids $!"
		partition=$((partition + 1))
	done
	failed=0
	for output in others $(seq "$partitions" | sed 's/^/api-/'); do
		pid=${pids%% *}
		pids=${pids#"$pid"}
		pids=${pids# }
		wait "$pid" || failed=1
		cat "$work/$output.out"
	done
	[ "$failed" -eq 0 ] || fail "the Go tests failed"
	vet_and_build
}

work=$(mktemp -d)
trap 'rm -rf "$work"' EXIT

case ${1:-all} in
all)
	[ $# -le 1 ] || usage
	run_all "$work"
	;;
others)
	[ $# -eq 1 ] || usage
	run_others "$work"
	vet_and_build
	;;
api)
	{ [ $# -eq 3 ] && is_count "$2" && is_count "$3" && [ "$2" -le "$3" ]; } || usage
	prepare_split "$3" "$work"
	run_api_partition "$work/split" "$2" "$3" "$work/api.log"
	;;
split)
	{ [ $# -eq 2 ] && is_count "$2"; } || usage
	prepare_split "$2" "$work"
	cat "$work/split"
	;;
*)
	usage
	;;
esac
