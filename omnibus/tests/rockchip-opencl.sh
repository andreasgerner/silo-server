#!/usr/bin/env bash
# Tests explicit runtime setup without loading a driver or changing host files.
set -euo pipefail
script="${1:?Pass configure-rockchip-opencl script path}"
work="$(mktemp -d)"
trap 'rm -rf "$work"' EXIT
SILO_ROCKCHIP_OPENCL_LIBRARY='' bash "$script"
if SILO_ROCKCHIP_OPENCL_LIBRARY="$work/missing.so" bash "$script"; then
    echo 'Missing library accepted' >&2
    exit 1
fi
: > "$work/libmali.so.1"
SILO_ROCKCHIP_OPENCL_LIBRARY="$work/libmali.so.1" \
SILO_ROCKCHIP_OPENCL_ICD_DIR="$work/icd" bash "$script"
[[ "$(cat "$work/icd/mali.icd")" == "$work/libmali.so.1" ]]
if SILO_ROCKCHIP_OPENCL_LIBRARY="$work/libmali.so.1" \
    SILO_ROCKCHIP_OPENCL_ICD_DIR=/ bash "$script"; then
    echo 'Root ICD directory accepted' >&2
    exit 1
fi
echo 'Explicit Rockchip ICD setup tests passed'
