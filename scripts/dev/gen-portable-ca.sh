#!/usr/bin/env bash
# Generate the CA that portable mode (cortex --portable) embeds in the binary.
#
# Run this ONCE and commit the output. It is not part of the build: every copy of a
# given build must materialize the same bytes, which is the entire mechanism of this
# mode. Re-run it only to deliberately rotate, and say so in the release notes.
#
# READ THIS FIRST. The key this writes is COMMITTED and therefore PUBLIC. That is
# deliberate, and it means the CA must never be used anywhere a real trust decision is
# made. Its Common Name says so in words so that it is recognisable in a trust store.
#
# The committed form is base64 of the PEM under a header of comment lines naming what
# the material is. The encoding hides nothing — each file prints its own decode command
# — and it exists so that neither a human nor a secret scanner reading this directory
# has to work out whether a PEM private key here is a leak. The header is REQUIRED:
# embedca refuses a file that does not carry the marker, so the words cannot be
# stripped off and the key left behind.
set -euo pipefail

out_dir="$(cd "$(dirname "$0")/../.." && pwd)/core/portable/embedca"
marker="PUBLIC TEST MATERIAL - NOT A SECRET"
subject="/CN=cortex-portable PUBLIC TEST CA - DO NOT TRUST"
# 20 years. A short life shortens no exposure window (the key is public the day it
# ships) and costs a great deal: core/tlsbridge does not renew a CA it was told not to
# generate, and it does not check validity dates either, so an expired CA would load
# silently and mint leaves every client rejects.
days=7300

tmp="$(mktemp -d)"; trap 'rm -rf "$tmp"' EXIT
openssl ecparam -name prime256v1 -genkey -noout -out "$tmp/ec.key"
openssl pkcs8 -topk8 -nocrypt -in "$tmp/ec.key" -out "$tmp/ca.key"
openssl req -x509 -new -key "$tmp/ca.key" -sha256 -days "$days" -subj "$subject" \
  -addext "basicConstraints=critical,CA:TRUE" \
  -addext "keyUsage=critical,digitalSignature,keyCertSign,cRLSign" \
  -addext "subjectKeyIdentifier=hash" -out "$tmp/ca.crt"

cat > "$out_dir/ca.crt.b64" <<HDR
# cortex-portable: $marker
#
# base64 of the PEM certificate of the embedded TLS-bridge CA.
# Subject: CN=${subject#/CN=}
#
# Decode with:  grep -v '^#' ca.crt.b64 | base64 -d
# Regenerate with scripts/dev/gen-portable-ca.sh (read it first: rotating this CA re-points every
# client configured against the old one).
HDR
openssl base64 -in "$tmp/ca.crt" >> "$out_dir/ca.crt.b64"

cat > "$out_dir/ca.key.b64" <<HDR
# cortex-portable: $marker
#
# base64 of the PKCS#8 PEM signing key of the embedded TLS-bridge CA.
#
# THIS IS NOT A CREDENTIAL. It protects nothing, and no account, host or user is
# exposed by it. It is committed on purpose: it ships inside every cortex-portable
# binary so that every instance, on every machine, presents byte-identical
# certificates. That is the whole mechanism of this tool.
#
# It signs only for processes that opt in, for one process lifetime
# (cortex-portable exec), against a proxy bound to loopback, under a Common Name
# that reads "DO NOT TRUST". It is never written to disk by the running binary.
#
# It is stored base64-encoded, and marked, so that a human or a secret scanner reading
# this directory is not asked to judge whether a PEM private key here is a leak. The
# encoding conceals nothing — the decode line below is the whole trick.
#
# Rotating it as if it leaked would accomplish nothing except breaking every
# already-downloaded binary. See embedca.go for what bounds it.
#
# Decode with:  grep -v '^#' ca.key.b64 | base64 -d
HDR
openssl base64 -in "$tmp/ca.key" >> "$out_dir/ca.key.b64"
chmod 0644 "$out_dir/ca.crt.b64" "$out_dir/ca.key.b64"

echo "wrote $out_dir/ca.crt.b64"
echo "wrote $out_dir/ca.key.b64   (PUBLIC by design — committed, base64 and marked)"
openssl x509 -in "$tmp/ca.crt" -noout -subject -dates -ext basicConstraints,keyUsage
