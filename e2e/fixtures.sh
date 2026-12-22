#!/bin/sh
# Test tones with real track names and lengths, so HolyArrs can match and import them.
set -eu
mkdir -p /data/app /data/downloads /data/incomplete /data/music /peer/downloads /peer/incomplete /share
chown -R 1000:1000 /data /peer
[ -e /share/.done ] && exit 0
tone() { # seconds, output, codec options
	s=$1 out=$2; shift 2
	ffmpeg -nostdin -v error -y -f lavfi -i "sine=frequency=440:sample_rate=44100:duration=$s" -ac 2 "$@" "$out"
}
album="Have a Nice Life - Deathconsciousness (2008)"
cd /share
mkdir -p "discs/$album/CD1" "discs/$album/CD2" "v0/$album V0" "mixed/$album mixed"
tab=$(printf '\t')
while IFS="$tab" read -r disc n seconds title; do
	tone "$seconds" "discs/$album/CD$disc/$(printf %02d "$n") - $title.flac" -sample_fmt s16 \
		-metadata artist="Have a Nice Life" -metadata album="Deathconsciousness" -metadata title="$title" -metadata disc="$disc" -metadata track="$n"
done </tracks.tsv
tone 5 "v0/$album V0/01 - Bloodhail?.mp3" -q:a 0
tone 5 "v0/$album V0/02 - Part: Two.mp3" -q:a 0
tone 5 "v0/$album V0/03 - Hunter.mp3" -q:a 0
tone 5 "mixed/$album mixed/01 - Bloodhail.flac" -sample_fmt s16
tone 5 "mixed/$album mixed/02 - Hunter.flac" -sample_fmt s16
tone 5 "mixed/$album mixed/03 - Telefony.mp3" -b:a 320k
touch .done
