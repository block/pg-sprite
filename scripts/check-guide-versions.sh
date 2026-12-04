#!/bin/bash
#
# Fail when the Supabase guide's tested versions do not name a compose image
# pin's version.
#
# Each pin has the form `image: repo:tag@sha256:<digest>`, and the paragraph
# under the guide's "What works today" heading states the versions that were
# tested. check-image-pins.sh proves a tag names its digest; this proves the
# guide names the tag, so a refresh that moves a tag and its digest together
# cannot leave the guide naming a version that never ran. The version must
# follow the image's name as the guide writes it (see short_name), so two
# images on the same version cannot stand in for each other: `Auth 2.197.0`,
# `` `supabase/postgres:17.6.1.136` ``. A tag's leading `v` is dropped
# (`v2.197.0` is written `2.197.0`), and the version must stand as its own
# word: `2.10` does not match `2.10.1` or `2.10-rc1`, but may end a sentence.
# Only the first paragraph under the heading is read.
#
# Reads only the two files: no registry, no Docker. Every `image:` line must
# be a pin in that form, on its own, as check-image-pins.sh also requires.
#
# Exit 1 means at least one pin's version is missing from the paragraph. Exit 2
# means the check could not run or is incomplete: a file is missing, the
# paragraph is not found, there are no pins, an `image:` line is not a pin the
# check can read, an image has no name in short_name, or a tag is not a dotted
# numeric version. `latest` and `14` cannot be named unambiguously; a suffixed
# tag such as `v2.197.0-rc1` is refused too, so pinning one needs this script
# changed first.
#
# Usage: scripts/check-guide-versions.sh [compose-file] [guide]
#        (defaults compose/supabase.yml and docs/supabase.md)

set -euo pipefail

# The defaults ask git for the checkout only when a path is not given, so the
# check runs outside a checkout when both are.
compose_file="${1:-$(git rev-parse --show-toplevel)/compose/supabase.yml}"
guide="${2:-$(git rev-parse --show-toplevel)/docs/supabase.md}"
for file in "$compose_file" "$guide"; do
	if [ ! -f "$file" ]; then
		echo "file not found: $file" >&2
		exit 2
	fi
done

heading='## What works today'
image_pattern='^[[:space:]]*image:'
pin_pattern='^[[:space:]]*image:[[:space:]]*["'\'']?([^"'\''@[:space:]]+)@(sha256:[0-9a-f]{64})["'\'']?[[:space:]]*$'

# is_heading reports whether a guide line is the heading, ignoring trailing
# spaces and a CRLF line ending.
is_heading() {
	local line="$1"
	[ "${line%"${line##*[![:space:]]}"}" = "$heading" ]
}

# has_heading reports whether the guide has the heading at all.
has_heading() {
	local line
	while IFS= read -r line || [ -n "$line" ]; do
		if is_heading "$line"; then
			return 0
		fi
	done <"$guide"
	return 1
}

# tested_paragraph prints the first paragraph after the heading, on one line,
# so a version is found wherever the prose wraps. A line of only spaces ends
# the paragraph, as it does in Markdown.
tested_paragraph() {
	local in_section=false started=false paragraph=""
	while IFS= read -r line || [ -n "$line" ]; do
		if [ "$in_section" = false ]; then
			if is_heading "$line"; then
				in_section=true
			fi
			continue
		fi
		if [ -z "${line//[[:space:]]/}" ]; then
			if [ "$started" = true ]; then
				break
			fi
			continue
		fi
		started=true
		paragraph="$paragraph $line"
	done <"$guide"
	printf '%s\n' "$paragraph"
}

# short_name prints the name the guide writes before an image's version, or
# nothing for an image the check does not know. A name ending in `:` is
# followed directly by the version, as in an image reference; any other is
# followed by whitespace, as in a sentence. An image added to the compose file
# needs a name here before the check passes, and a fork that checks its own
# compose file and guide adds its images here. A case statement rather than an
# associative array keeps the script running on macOS's bash 3.2.
short_name() {
	case "$1" in
	supabase/postgres) echo "supabase/postgres:" ;;
	postgrest/postgrest) echo "PostgREST" ;;
	supabase/supavisor) echo "Supavisor" ;;
	supabase/gotrue) echo "Auth" ;;
	supabase/realtime) echo "Realtime" ;;
	esac
}

# is_version reports whether a tag, its leading `v` dropped, is a dotted
# numeric version such as `2.197.0`.
is_version() {
	[[ "$1" =~ ^[0-9]+([.][0-9]+)+$ ]]
}

# names_version reports whether the paragraph holds the version right after
# the image's name: the name not preceded by a letter, digit, `_`, `.`, `/` or
# `-`, and the version not followed by a letter, digit, `_`, a dot and a digit,
# or a pre-release or build suffix (`2.197.0rc1`, `2.197.0-rc1` and
# `2.197.0+build5` are other releases).
names_version() {
	local name="$1" version="$2" paragraph="$3"
	local separator='[[:space:]]+'
	if [[ "$name" == *: ]]; then
		separator=''
	fi
	local escaped_name="${name//./[.]}"
	local escaped="${version//./[.]}"
	local word="(^|[^[:alnum:]_./-])${escaped_name}${separator}${escaped}([^[:alnum:]_.+-]|[.]([^0-9]|$)|$)"
	[[ "$paragraph" =~ $word ]]
}

if ! has_heading; then
	echo "heading \"$heading\" not found in $guide; the tested versions go in the first paragraph under it" >&2
	exit 2
fi
paragraph=$(tested_paragraph)
if [ -z "${paragraph//[[:space:]]/}" ]; then
	echo "no paragraph under \"$heading\" in $guide to hold the tested versions" >&2
	exit 2
fi

pins=0
line_number=0
missing=()
unchecked=()
while IFS= read -r line || [ -n "$line" ]; do
	line_number=$((line_number + 1))
	if [[ ! "$line" =~ $image_pattern ]]; then
		continue
	fi
	if [[ ! "$line" =~ $pin_pattern ]]; then
		unchecked+=("line $line_number is not an image: repo:tag@sha256:... pin the check can read: ${line#"${line%%[![:space:]]*}"}")
		continue
	fi
	ref="${BASH_REMATCH[1]}"
	pins=$((pins + 1))
	name="${ref##*/}"
	if [[ "$name" != *:* ]]; then
		unchecked+=("$ref has no tag to name a version")
		continue
	fi
	tag="${ref##*:}"
	version="${tag#v}"
	image="${ref%:*}"
	short=$(short_name "$image")
	if [ -z "$short" ]; then
		unchecked+=("$ref: $image has no name in short_name in scripts/check-guide-versions.sh for the guide to write before its version")
		continue
	fi
	if ! is_version "$version"; then
		unchecked+=("$ref: tag $tag is not a dotted numeric version the guide can name")
		continue
	fi
	written="$short $version"
	if [[ "$short" == *: ]]; then
		written="$short$version"
	fi
	if names_version "$short" "$version" "$paragraph"; then
		echo "ok      $ref -> $written"
	else
		missing+=("$ref: the guide's tested versions do not name $written")
	fi
done <"$compose_file"

if [ "$pins" -eq 0 ] && [ "${#unchecked[@]}" -eq 0 ]; then
	echo "no image: repo:tag@sha256:... pins found in $compose_file" >&2
	exit 2
fi

for entry in "${unchecked[@]+"${unchecked[@]}"}"; do
	echo "UNCHECKED    $entry" >&2
done
for entry in "${missing[@]+"${missing[@]}"}"; do
	echo "MISSING      $entry" >&2
done

if [ "${#missing[@]}" -gt 0 ]; then
	echo "${#missing[@]} pins in $compose_file are not named under \"$heading\" in $guide; update the tested versions to the pinned ones; they are read from the first paragraph under the heading only" >&2
	exit 1
fi
if [ "${#unchecked[@]}" -gt 0 ]; then
	echo "${#unchecked[@]} images in $compose_file could not be checked against $guide" >&2
	exit 2
fi
echo "all $pins pinned versions in $compose_file are named in $guide"
