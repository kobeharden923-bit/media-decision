#!/usr/bin/env bash
set -euo pipefail
ROOT="$(cd "$(dirname "${BASH_SOURCE[0]}")/.." && pwd)"
cd "$ROOT"
mkdir -p bin
xcrun swiftc -O -o bin/vision-helper tools/vision-helper/main.swift
echo "built bin/vision-helper"
