#!/usr/bin/env bash
# Builds GoChat.apk with the Android SDK tools only (no Gradle needed).
#
#   ./android/build.sh            → android/build/GoChat.apk
#
# Needs: ANDROID_HOME (Android SDK with build-tools + a platform), JDK 17+.
# Signing key: ~/.android/gochat-release.jks is created on first run. Keep it:
# Android only installs an update over an older version if both are signed with the same key.
set -euo pipefail

cd "$(dirname "$0")"
SDK="${ANDROID_HOME:-${ANDROID_SDK_ROOT:-$HOME/Library/Android/sdk}}"
BT="$SDK/build-tools/$(ls "$SDK/build-tools" | sort -V | tail -1)"
PLATFORM="${ANDROID_PLATFORM:-android-34}"
ANDROID_JAR="$SDK/platforms/$PLATFORM/android.jar"
[ -f "$ANDROID_JAR" ] || { echo "missing $ANDROID_JAR (set ANDROID_PLATFORM)"; exit 1; }

# Prefer a JDK 17/21 (Android Studio's bundled one works).
if [ -z "${JAVA_HOME:-}" ]; then
  JAVA_HOME="$(/usr/libexec/java_home -v 21 2>/dev/null || /usr/libexec/java_home -v 17 2>/dev/null || true)"
  [ -z "$JAVA_HOME" ] && [ -d "/Applications/Android Studio.app/Contents/jbr/Contents/Home" ] \
    && JAVA_HOME="/Applications/Android Studio.app/Contents/jbr/Contents/Home"
fi
export JAVA_HOME
JAVAC="${JAVA_HOME:+$JAVA_HOME/bin/}javac"
KEYTOOL="${JAVA_HOME:+$JAVA_HOME/bin/}keytool"

KEYSTORE="${GOCHAT_KEYSTORE:-$HOME/.android/gochat-release.jks}"
KS_PASS="${GOCHAT_KEYSTORE_PASS:-gochat-local}"

OUT=build
rm -rf "$OUT"
mkdir -p "$OUT/res" "$OUT/gen" "$OUT/classes" "$OUT/dex"

echo "→ resources"
"$BT/aapt2" compile --dir res -o "$OUT/res/res.zip"
"$BT/aapt2" link -o "$OUT/unsigned.apk" -I "$ANDROID_JAR" \
  --manifest AndroidManifest.xml --java "$OUT/gen" "$OUT/res/res.zip" --auto-add-overlay

echo "→ java"
"$JAVAC" -source 17 -target 17 -encoding UTF-8 -Xlint:-options -Xlint:-deprecation \
  -classpath "$ANDROID_JAR" -d "$OUT/classes" \
  $(find src "$OUT/gen" -name '*.java')

echo "→ dex"
"$BT/d8" --release --min-api 26 --lib "$ANDROID_JAR" --output "$OUT/dex" \
  $(find "$OUT/classes" -name '*.class')
(cd "$OUT/dex" && zip -q ../unsigned.apk classes.dex)

echo "→ sign"
if [ ! -f "$KEYSTORE" ]; then
  mkdir -p "$(dirname "$KEYSTORE")"
  "$KEYTOOL" -genkeypair -keystore "$KEYSTORE" -storepass "$KS_PASS" -keypass "$KS_PASS" \
    -alias gochat -keyalg RSA -keysize 2048 -validity 10000 -dname "CN=GoChat" >/dev/null
  echo "  created signing key $KEYSTORE"
fi
"$BT/zipalign" -f -p 4 "$OUT/unsigned.apk" "$OUT/aligned.apk"
"$BT/apksigner" sign --ks "$KEYSTORE" --ks-pass "pass:$KS_PASS" --ks-key-alias gochat \
  --out "$OUT/GoChat.apk" "$OUT/aligned.apk"
"$BT/apksigner" verify "$OUT/GoChat.apk"

echo "✓ $(pwd)/$OUT/GoChat.apk ($(du -h "$OUT/GoChat.apk" | cut -f1))"
