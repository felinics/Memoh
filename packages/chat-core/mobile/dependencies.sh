#!/bin/sh
set -eu
dest="${1:?Specify a temporary directory for JVM test dependencies}"
mkdir -p "$dest"
fetch_jar() {
  path="$1"
  file="$dest/${path##*/}.jar"
  if [ ! -f "$file" ]; then
    curl --fail --silent --show-error --location "https://repo.maven.apache.org/maven2/$path.jar" -o "$file"
  fi
  printf '%s  %s\n' "$2" "$file" | shasum -a 256 -c -
}
fetch_jar com/squareup/okhttp3/okhttp/4.12.0/okhttp-4.12.0 b1050081b14bb7a3a7e55a4d3ef01b5dcfabc453b4573a4fc019767191d5f4e0
fetch_jar com/squareup/okio/okio-jvm/3.6.0/okio-jvm-3.6.0 67543f0736fc422ae927ed0e504b98bc5e269fda0d3500579337cb713da28412
fetch_jar org/jetbrains/kotlinx/kotlinx-coroutines-core-jvm/1.9.0/kotlinx-coroutines-core-jvm-1.9.0 ad89c2892235e670f222d819cb3d81188143cb19a05b59df9889ae4269f5c70a
fetch_jar org/json/json/20250517/json-20250517 3ea61b2a06e31edf1c91134fe9106b0ebb16628be169f3db75bc7a2b06b45796
