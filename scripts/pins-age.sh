#!/bin/sh
# pins-age: how old the pinned browser builds are (SR2 L10). A pin's age is the time since the commit that last
# changed it: Chrome's version in the Dockerfile (ARG CHROME_VERSION) and Camoufox's, which the pinned camoucat
# package names (worker/requirements/camoufox.lock). Past MAX_DAYS (30) it fails: bump the pin (release checklist).
# Commit a bump before you run it: an uncommitted change counts from the commit before. No network.
set -eu
MAX_DAYS=${MAX_DAYS:-30}
now=$(date +%s)
found=0
old=0

# pin NAME FILE PATTERN: the pin of NAME is the first line of FILE that PATTERN (a basic regex) matches.
pin() {
	name=$1 file=$2 pattern=$3
	if [ ! -f "$file" ] || ! line=$(grep -m 1 -e "$pattern" "$file"); then
		echo "$name: no pin in this tree ($file)"
		return 0
	fi
	found=$((found + 1))
	at=$(git log -1 --format=%ct -G "$pattern" -- "$file")
	if [ -z "$at" ]; then
		echo "$name: $line is not committed yet"
		old=1
		return 0
	fi
	day=$(TZ=Europe/Warsaw git log -1 --date=format-local:%Y-%m-%d --format=%cd -G "$pattern" -- "$file")
	age=$(((now - at) / 86400))
	state=ok
	if [ "$age" -gt "$MAX_DAYS" ]; then
		state="TOO OLD (more than $MAX_DAYS days): bump it"
		old=1
	fi
	shown=${line#ARG }
	echo "$name: ${shown%% *} pinned $day, $age days ago: $state"
}

pin chrome Dockerfile '^ARG CHROME_VERSION='
pin camoufox worker/requirements/camoufox.lock '^camoucat=='

if [ "$found" -eq 0 ]; then
	echo "no browser pin in this tree: run it where the worker's image stages are"
	exit 2
fi
exit "$old"
