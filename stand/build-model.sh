#!/bin/sh
set -eu

if [ "$#" -ne 2 ]; then
    printf 'Usage: sh build-model.sh SCENARIO NS3_DIRECTORY\n' >&2
    exit 2
fi

source=$(realpath -- "$1")
cd "$2"
if [ ! "$source" -ef scratch/vmlab-gateway.cc ]; then
    cp -- "$source" scratch/vmlab-gateway.cc
fi
fingerprint=$(sha256sum scratch/vmlab-gateway.cc)
printf '#define VMLAB_SOURCE_SHA256 "%s"\n' "${fingerprint%% *}" > scratch/vmlab-build-source.h
./ns3 build vmlab-gateway -j 2
