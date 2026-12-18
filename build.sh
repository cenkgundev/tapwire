#!/usr/bin/env bash
set -euo pipefail

ROOT_DIR="$(cd "$(dirname "${BASH_SOURCE[0]}")" && pwd)"
cd "$ROOT_DIR"

if [[ -z "${JAVA_HOME:-}" ]]; then
  if [[ -d "/opt/homebrew/opt/openjdk@17/libexec/openjdk.jdk/Contents/Home" ]]; then
    export JAVA_HOME="/opt/homebrew/opt/openjdk@17/libexec/openjdk.jdk/Contents/Home"
  elif command -v /usr/libexec/java_home >/dev/null 2>&1; then
    export JAVA_HOME="$(/usr/libexec/java_home -v 17 2>/dev/null || /usr/libexec/java_home)"
  fi
fi

JAVAC="${JAVA_HOME:+$JAVA_HOME/bin/}javac"
D8="${D8:-$(command -v d8 || echo /opt/homebrew/bin/d8)}"
GO="${GO:-$(command -v go || echo /opt/homebrew/bin/go)}"
ANDROID_JAR="${ANDROID_JAR:-$ROOT_DIR/.sdk/android.jar}"

if [[ ! -f "$ANDROID_JAR" ]]; then
  echo "error: android.jar not found at $ANDROID_JAR (set ANDROID_JAR or place it in .sdk/android.jar)" >&2
  exit 1
fi

mkdir -p build/classes dist
rm -rf build/classes/*

echo "==> Compiling device daemon (Java -> .class)"
"$JAVAC" -source 11 -target 11 -cp "$ANDROID_JAR" \
  -d "$ROOT_DIR/build/classes" \
  "$ROOT_DIR/device/src/dev/tapwire/"*.java

echo "==> Dexing classes -> dist/tapwire.jar"
CLASS_FILES=()
while IFS= read -r -d '' f; do
  CLASS_FILES+=("$f")
done < <(find "$ROOT_DIR/build/classes" -name '*.class' -print0)

"$D8" --min-api 26 --output "$ROOT_DIR/dist/tapwire.jar" "${CLASS_FILES[@]}"

echo "==> Building host binary -> dist/tapwire"
(cd "$ROOT_DIR/host" && "$GO" build -o "$ROOT_DIR/dist/tapwire" ./cmd/tapwire)

echo "==> Build complete:"
ls -lh "$ROOT_DIR/dist/tapwire.jar" "$ROOT_DIR/dist/tapwire"
