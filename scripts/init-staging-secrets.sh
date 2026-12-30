#!/usr/bin/env bash
set -euo pipefail
umask 077

# Idempotent Cordova v1 staging secret, mTLS PKI, ACL, JAAS, .env, and host-hardening bootstrap.
# NEVER enables MONERO_NETWORK=mainnet. NEVER prints secret values to stdout.
#
# Usage:
#   scripts/init-staging-secrets.sh [options]
#
# Options:
#   --output-dir <dir>         Target directory (default: .local/staging)
#   --host-role <role>         primary | replica | both (default: both)
#   --primary-host <host>      Primary Redis/host DNS name for SANs & REDIS_PRIMARY_HOST (default: redis)
#   --primary-ip <ip>          Optional primary host IP for SANs
#   --replica-host <host>      Replica Redis DNS name for SANs (default: redis-replica)
#   --replica-ip <ip>          Optional replica host IP for SANs
#   --public-host <host>       Public staging hostname for Nginx TLS & PUBLIC_ORIGIN
#                              (default: staging.cordova.example.invalid)
#   --kafka-san <san>          Extra Kafka SAN entry (repeatable, e.g. DNS:kafka-a.internal or IP:10.0.0.10)
#   --ca-dir <dir>             Optional directory containing pre-existing Redis ca.crt/ca.key for replica role
#   --network <net>            stagenet | testnet (default: stagenet; mainnet is rejected)
#   --cert-days <days>         Leaf certificate validity in days (default: 365)
#   --ca-days <days>           CA certificate validity in days (default: 1825)
#   --restic-repo <uri>        Optional RESTIC_REPOSITORY value for .env and restic.env
#   --dry-run                  Show planned actions without writing files or changing host state
#   --apply-host-hardening     Apply Linux host hardening (disable swap + core dumps); requires root
#   --force                    Overwrite existing generated files
#   -h, --help                 Show this help message

SCRIPT_DIR="$(cd "$(dirname "${BASH_SOURCE[0]}")" && pwd)"
REPO_ROOT="$(cd "$SCRIPT_DIR/.." && pwd)"
ACL_TEMPLATE="$REPO_ROOT/infra/redis/acl.template"
KAFKA_IMAGE="apache/kafka:4.0.0@sha256:3f7b939115cd4872e9cee9369d80bd69712fde55f9902f46d793f64848dedc75"

OUTPUT_DIR=".local/staging"
HOST_ROLE="both"
PRIMARY_HOST="redis"
PRIMARY_IP=""
REPLICA_HOST="redis-replica"
REPLICA_IP=""
PUBLIC_HOST="staging.cordova.example.invalid"
CA_DIR=""
MONERO_NET="stagenet"
CERT_DAYS="365"
CA_DAYS="1825"
RESTIC_REPO="s3:https://backup-bucket.example.invalid/cordova-staging-backups"
DRY_RUN=0
APPLY_HARDENING=0
FORCE=0
KAFKA_EXTRA_SANS=()

usage() {
  sed -n '4,29p' "${BASH_SOURCE[0]}" | sed 's/^# \{0,1\}//'
}

die() {
  printf 'FAIL: %s\n' "$*" >&2
  exit 1
}

log() {
  printf '%s\n' "$*"
}

while [ "$#" -gt 0 ]; do
  case "$1" in
    --output-dir)
      [ "$#" -ge 2 ] || die "--output-dir requires a value"
      OUTPUT_DIR="$2"
      shift 2
      ;;
    --host-role)
      [ "$#" -ge 2 ] || die "--host-role requires a value"
      HOST_ROLE="$2"
      shift 2
      ;;
    --primary-host)
      [ "$#" -ge 2 ] || die "--primary-host requires a value"
      PRIMARY_HOST="$2"
      shift 2
      ;;
    --primary-ip)
      [ "$#" -ge 2 ] || die "--primary-ip requires a value"
      PRIMARY_IP="$2"
      shift 2
      ;;
    --replica-host)
      [ "$#" -ge 2 ] || die "--replica-host requires a value"
      REPLICA_HOST="$2"
      shift 2
      ;;
    --replica-ip)
      [ "$#" -ge 2 ] || die "--replica-ip requires a value"
      REPLICA_IP="$2"
      shift 2
      ;;
    --public-host)
      [ "$#" -ge 2 ] || die "--public-host requires a value"
      PUBLIC_HOST="$2"
      shift 2
      ;;
    --kafka-san)
      [ "$#" -ge 2 ] || die "--kafka-san requires a value"
      KAFKA_EXTRA_SANS+=("$2")
      shift 2
      ;;
    --ca-dir)
      [ "$#" -ge 2 ] || die "--ca-dir requires a value"
      CA_DIR="$2"
      shift 2
      ;;
    --network)
      [ "$#" -ge 2 ] || die "--network requires a value"
      MONERO_NET="$2"
      shift 2
      ;;
    --cert-days)
      [ "$#" -ge 2 ] || die "--cert-days requires a value"
      CERT_DAYS="$2"
      shift 2
      ;;
    --ca-days)
      [ "$#" -ge 2 ] || die "--ca-days requires a value"
      CA_DAYS="$2"
      shift 2
      ;;
    --restic-repo)
      [ "$#" -ge 2 ] || die "--restic-repo requires a value"
      RESTIC_REPO="$2"
      shift 2
      ;;
    --dry-run)
      DRY_RUN=1
      shift
      ;;
    --apply-host-hardening)
      APPLY_HARDENING=1
      shift
      ;;
    --force)
      FORCE=1
      shift
      ;;
    -h|--help)
      usage
      exit 0
      ;;
    *)
      die "unknown option: $1 (use --help)"
      ;;
  esac
done

# Hard safety guardrails
case "$HOST_ROLE" in
  primary|replica|both) ;;
  *) die "--host-role must be primary, replica, or both (got: $HOST_ROLE)" ;;
esac

case "$MONERO_NET" in
  stagenet|testnet) ;;
  mainnet) die "MONERO_NETWORK=mainnet is strictly forbidden in staging bootstrap" ;;
  *) die "--network must be stagenet or testnet (got: $MONERO_NET)" ;;
esac

if ! { [[ "$CERT_DAYS" =~ ^[0-9]+$ ]] && [ "$CERT_DAYS" -gt 0 ]; }; then
  die "--cert-days must be a positive integer"
fi
if ! { [[ "$CA_DAYS" =~ ^[0-9]+$ ]] && [ "$CA_DAYS" -gt 0 ]; }; then
  die "--ca-days must be a positive integer"
fi
[ -f "$ACL_TEMPLATE" ] || die "missing Redis ACL template: $ACL_TEMPLATE"

# Convert path for native Windows tools (OpenSSL / Docker) when running under Git Bash/MSYS2
native_path() {
  local p="$1"
  if command -v cygpath >/dev/null 2>&1; then
    cygpath -m "$p"
  else
    printf '%s' "$p"
  fi
}

abs_path() {
  local p="$1"
  python3 - "$p" <<'PY'
import os, sys
print(os.path.abspath(sys.argv[1]).replace("\\", "/"))
PY
}

# Check required tools
for tool in openssl python3; do
  command -v "$tool" >/dev/null 2>&1 || die "required tool not found in PATH: $tool"
done

OUT_ABS="$(abs_path "$OUTPUT_DIR")"
SECRETS_DIR="$OUT_ABS/secrets"
CONFIG_DIR="$OUT_ABS/config"
REDIS_DIR="$OUT_ABS/redis"
REDIS_TLS_DIR="$OUT_ABS/tls/redis"
KAFKA_TLS_DIR="$OUT_ABS/tls/kafka"
NGINX_TLS_DIR="$OUT_ABS/tls/nginx"
ENV_FILE="$OUT_ABS/.env"
ACL_FILE="$REDIS_DIR/users.acl"

WORK_DIR=""
cleanup() {
  if [ -n "$WORK_DIR" ] && [ -d "$WORK_DIR" ]; then
    rm -rf "$WORK_DIR"
  fi
}
trap cleanup EXIT

should_write() {
  local target="$1"
  if [ "$FORCE" -eq 1 ] || [ ! -s "$target" ]; then
    return 0
  fi
  return 1
}

rand_hex() {
  local nbytes="$1"
  openssl rand -hex "$nbytes"
}

gen_cluster_id() {
  python3 - <<'PY'
import base64, uuid
raw = uuid.uuid4().bytes
print(base64.urlsafe_b64encode(raw).decode("ascii").rstrip("="))
PY
}

write_secret_hex() {
  local path="$1"
  local nbytes="$2"
  if ! should_write "$path"; then
    log "KEEP secret: $path"
    return 0
  fi
  if [ "$DRY_RUN" -eq 1 ]; then
    log "DRY-RUN write secret (0600, ${nbytes}B hex): $path"
    return 0
  fi
  local val
  val="$(rand_hex "$nbytes")"
  printf '%s\n' "$val" > "$path"
  chmod 0600 "$path"
  log "CREATE secret (0600): $path"
}

write_ed25519_pem() {
  local path="$1"
  if ! should_write "$path"; then
    log "KEEP ed25519 key: $path"
    return 0
  fi
  if [ "$DRY_RUN" -eq 1 ]; then
    log "DRY-RUN generate Ed25519 PKCS#8 private key (0600): $path"
    return 0
  fi
  openssl genpkey -algorithm ED25519 -out "$(native_path "$path")" >/dev/null 2>&1
  chmod 0600 "$path"
  log "CREATE ed25519 key (0600): $path"
}

gen_ca() {
  local dir="$1"
  local cn="$2"
  local ca_key="$dir/ca.key"
  local ca_crt="$dir/ca.crt"
  if [ "$FORCE" -eq 0 ] && [ -s "$ca_key" ] && [ -s "$ca_crt" ]; then
    log "KEEP CA: $ca_crt"
    return 0
  fi
  if [ "$DRY_RUN" -eq 1 ]; then
    log "DRY-RUN generate CA (ECDSA P-256, ${CA_DAYS}d): $ca_crt ($cn)"
    return 0
  fi
  local ext
  ext="$WORK_DIR/ca-$(basename "$dir").ext"
  cat > "$ext" <<EOF
[req]
distinguished_name = dn
x509_extensions = v3_ca
prompt = no

[dn]
CN = $cn

[v3_ca]
basicConstraints = critical, CA:TRUE, pathlen:0
keyUsage = critical, keyCertSign, cRLSign
subjectKeyIdentifier = hash
authorityKeyIdentifier = keyid:always,issuer
EOF
  openssl ecparam -name prime256v1 -genkey -noout -out "$(native_path "$ca_key")"
  MSYS_NO_PATHCONV=1 openssl req -new -x509 -sha256 -days "$CA_DAYS" \
    -key "$(native_path "$ca_key")" \
    -out "$(native_path "$ca_crt")" \
    -config "$(native_path "$ext")" >/dev/null 2>&1
  chmod 0600 "$ca_key"
  chmod 0644 "$ca_crt"
  log "CREATE CA: $ca_crt ($cn)"
}

gen_leaf_cert() {
  local dir="$1"
  local name="$2"
  local cn="$3"
  local eku="$4"
  shift 4
  local sans=("$@")
  local key="$dir/${name}.key"
  local crt="$dir/${name}.crt"
  local ca_key="$dir/ca.key"
  local ca_crt="$dir/ca.crt"

  if [ "$FORCE" -eq 0 ] && [ -s "$key" ] && [ -s "$crt" ]; then
    log "KEEP cert: $crt"
    return 0
  fi
  if [ "$DRY_RUN" -eq 1 ]; then
    log "DRY-RUN generate cert (${CERT_DAYS}d, eku=$eku): $crt (SANs: ${sans[*]:-none})"
    return 0
  fi

  local base safe_name csr ext
  base="$(basename "$dir")"
  safe_name="${name//\//-}"
  csr="$WORK_DIR/${safe_name}-${base}.csr"
  ext="$WORK_DIR/${safe_name}-${base}.ext"
  local san_line=""
  local entry
  for entry in "${sans[@]}"; do
    if [ -z "$san_line" ]; then
      san_line="$entry"
    else
      san_line="${san_line},${entry}"
    fi
  done

  {
    printf 'basicConstraints = CA:FALSE\n'
    printf 'keyUsage = critical, digitalSignature, keyEncipherment\n'
    printf 'extendedKeyUsage = %s\n' "$eku"
    printf 'subjectKeyIdentifier = hash\n'
    printf 'authorityKeyIdentifier = keyid,issuer\n'
    if [ -n "$san_line" ]; then
      printf 'subjectAltName = %s\n' "$san_line"
    fi
  } > "$ext"

  openssl ecparam -name prime256v1 -genkey -noout -out "$(native_path "$key")"
  MSYS_NO_PATHCONV=1 openssl req -new -sha256 \
    -subj "/CN=${cn}" \
    -key "$(native_path "$key")" \
    -out "$(native_path "$csr")" >/dev/null 2>&1
  MSYS_NO_PATHCONV=1 openssl x509 -req -sha256 -days "$CERT_DAYS" \
    -in "$(native_path "$csr")" \
    -CA "$(native_path "$ca_crt")" \
    -CAkey "$(native_path "$ca_key")" \
    -CAcreateserial \
    -CAserial "$(native_path "$WORK_DIR/$(basename "$dir").srl")" \
    -out "$(native_path "$crt")" \
    -extfile "$(native_path "$ext")" >/dev/null 2>&1
  chmod 0600 "$key"
  chmod 0644 "$crt"
  log "CREATE cert: $crt"
}

gen_kafka_stores() {
  local keystore="$KAFKA_TLS_DIR/kafka.keystore.p12"
  local truststore="$KAFKA_TLS_DIR/kafka.truststore.p12"
  local ks_pass_file="$SECRETS_DIR/kafka_keystore_password"
  local ts_pass_file="$SECRETS_DIR/kafka_truststore_password"
  local ks_creds="$KAFKA_TLS_DIR/kafka_keystore_creds"
  local key_creds="$KAFKA_TLS_DIR/kafka_key_creds"
  local ts_creds="$KAFKA_TLS_DIR/kafka_truststore_creds"

  if should_write "$keystore"; then
    if [ "$DRY_RUN" -eq 1 ]; then
      log "DRY-RUN export PKCS#12 keystore: $keystore"
    else
      openssl pkcs12 -export \
        -in "$(native_path "$KAFKA_TLS_DIR/broker.crt")" \
        -inkey "$(native_path "$KAFKA_TLS_DIR/broker.key")" \
        -certfile "$(native_path "$KAFKA_TLS_DIR/ca.crt")" \
        -name cordova-kafka-broker \
        -out "$(native_path "$keystore")" \
        -passout "file:$(native_path "$ks_pass_file")"
      chmod 0600 "$keystore"
      log "CREATE PKCS#12 keystore (0600): $keystore"
    fi
  else
    log "KEEP PKCS#12 keystore: $keystore"
  fi

  if should_write "$truststore"; then
    if [ "$DRY_RUN" -eq 1 ]; then
      log "DRY-RUN export PKCS#12 truststore: $truststore"
    else
      rm -f "$truststore"
      if command -v keytool >/dev/null 2>&1; then
        keytool -importcert -trustcacerts -noprompt \
          -alias cordova-kafka-ca \
          -file "$(native_path "$KAFKA_TLS_DIR/ca.crt")" \
          -keystore "$(native_path "$truststore")" \
          -storetype PKCS12 \
          -storepass:file "$(native_path "$ts_pass_file")" >/dev/null
        chmod 0600 "$truststore"
        log "CREATE PKCS#12 truststore via keytool (0600): $truststore"
      elif command -v docker >/dev/null 2>&1 && docker image inspect "$KAFKA_IMAGE" >/dev/null 2>&1; then
        MSYS_NO_PATHCONV=1 docker run --rm \
          --user "$(id -u):$(id -g)" \
          --entrypoint keytool \
          -v "$(native_path "$KAFKA_TLS_DIR"):/certs:rw" \
          -v "$(native_path "$ts_pass_file"):/run/ts_pass:ro" \
          "$KAFKA_IMAGE" \
          -importcert -trustcacerts -noprompt \
          -alias cordova-kafka-ca \
          -file /certs/ca.crt \
          -keystore /certs/kafka.truststore.p12 \
          -storetype PKCS12 \
          -storepass:file /run/ts_pass >/dev/null
        chmod 0600 "$truststore"
        log "CREATE PKCS#12 truststore via cached Kafka image keytool (0600): $truststore"
      else
        die "keytool (or cached $KAFKA_IMAGE containing keytool) is required to build JVM-compatible $truststore"
      fi
    fi
  else
    log "KEEP PKCS#12 truststore: $truststore"
  fi

  write_kafka_cred_file "$ks_creds" "$ks_pass_file"
  write_kafka_cred_file "$key_creds" "$ks_pass_file"
  write_kafka_cred_file "$ts_creds" "$ts_pass_file"

  local props_file="$KAFKA_TLS_DIR/kafka_creds.properties"
  if should_write "$props_file"; then
    if [ "$DRY_RUN" -eq 1 ]; then
      log "DRY-RUN write Kafka FileConfigProvider properties (0600): $props_file"
    else
      local ks_pw ts_pw
      ks_pw="$(tr -d '\r\n' < "$ks_pass_file")"
      ts_pw="$(tr -d '\r\n' < "$ts_pass_file")"
      {
        printf 'keystore_password=%s\n' "$ks_pw"
        printf 'key_password=%s\n' "$ks_pw"
        printf 'truststore_password=%s\n' "$ts_pw"
      } > "$props_file"
      chmod 0600 "$props_file"
      log "CREATE Kafka FileConfigProvider properties (0600): $props_file"
    fi
  else
    log "KEEP Kafka FileConfigProvider properties: $props_file"
  fi
}

write_kafka_cred_file() {
  local cred_file="$1"
  local src_file="$2"
  local cred_val
  if should_write "$cred_file"; then
    if [ "$DRY_RUN" -eq 1 ]; then
      log "DRY-RUN write Kafka credential file (0600, no CRLF): $cred_file"
    else
      cred_val="$(tr -d '\r\n' < "$src_file")"
      printf '%s' "$cred_val" > "$cred_file"
      chmod 0600 "$cred_file"
      log "CREATE Kafka credential file (0600): $cred_file"
    fi
  else
    log "KEEP Kafka credential file: $cred_file"
  fi
}

write_kafka_jaas() {
  local jaas="$KAFKA_TLS_DIR/kafka_jaas.conf"
  if ! should_write "$jaas"; then
    log "KEEP Kafka JAAS: $jaas"
    return 0
  fi
  if [ "$DRY_RUN" -eq 1 ]; then
    log "DRY-RUN render Kafka JAAS config (0600): $jaas"
    return 0
  fi
  local broker_pw
  broker_pw="$(tr -d '\r\n' < "$SECRETS_DIR/kafka_broker_password")"
  cat > "$jaas" <<EOF
// Cordova Kafka 4.0 KRaft SCRAM-SHA-256 inter-broker JAAS config
// Register broker/client SCRAM credentials in KRaft metadata using kafka-configs.sh.
KafkaServer {
    org.apache.kafka.common.security.scram.ScramLoginModule required
    username="cordova-broker"
    password="${broker_pw}";
};
EOF
  chmod 0600 "$jaas"
  log "CREATE Kafka JAAS (0600): $jaas"
}

write_monero_rpc_conf() {
  local conf="$SECRETS_DIR/monero-wallet-rpc.conf"
  if ! should_write "$conf"; then
    log "KEEP monero-wallet-rpc.conf: $conf"
    return 0
  fi
  if [ "$DRY_RUN" -eq 1 ]; then
    log "DRY-RUN render monero-wallet-rpc.conf (0600): $conf"
    return 0
  fi
  local rpc_pw
  rpc_pw="$(tr -d '\r\n' < "$SECRETS_DIR/monero_wallet_rpc_pass")"
  printf 'rpc-login=cordova-wallet-rpc:%s\n' "$rpc_pw" > "$conf"
  chmod 0600 "$conf"
  log "CREATE monero-wallet-rpc.conf (0600): $conf"
}

render_redis_acl() {
  if ! should_write "$ACL_FILE"; then
    log "KEEP Redis ACL: $ACL_FILE"
    return 0
  fi
  if [ "$DRY_RUN" -eq 1 ]; then
    log "DRY-RUN render Redis ACL from $ACL_TEMPLATE -> $ACL_FILE (0600)"
    return 0
  fi
  python3 - "$(native_path "$ACL_TEMPLATE")" "$(native_path "$ACL_FILE")" "$(native_path "$SECRETS_DIR")" <<'PY'
import os, re, sys

tmpl_path, out_path, secrets_dir = sys.argv[1:4]
with open(tmpl_path, "r", encoding="utf-8") as f:
    text = f.read()

mapping = {
    "REDIS_PASSWORD_SERVER": "redis_password_server",
    "REDIS_PASSWORD_PAYMENTS": "redis_password_payments",
    "REDIS_PASSWORD_PUBLISHER": "redis_password_publisher",
    "REDIS_PASSWORD_RANKER": "redis_password_ranker",
    "REDIS_PASSWORD_PROJECTIONS": "redis_password_projections",
    "REDIS_PASSWORD_REPLICA": "redis_password_replica",
    "REDIS_PASSWORD_BACKUP": "redis_password_backup",
}

for var, fname in mapping.items():
    p = os.path.join(secrets_dir, fname)
    if os.path.exists(p):
        with open(p, "r", encoding="utf-8") as sf:
            pw = sf.read().strip()
        text = text.replace("${" + var + "}", pw)

leftover = re.findall(r"\$\{[A-Z0-9_]+\}", text)
if leftover:
    raise SystemExit(f"FAIL: unrendered placeholders in ACL: {leftover}")

with open(out_path, "w", encoding="utf-8", newline="\n") as out:
    out.write(text)
PY
  chmod 0600 "$ACL_FILE"
  log "CREATE Redis ACL (0600): $ACL_FILE"
}

write_config_stubs() {
  local pins="$CONFIG_DIR/model-pins.json"
  local models="$CONFIG_DIR/tokenizer-models.json"
  local restic_env="$CONFIG_DIR/restic.env"
  local restic_init="$CONFIG_DIR/restic-init.sh"

  if should_write "$pins"; then
    if [ "$DRY_RUN" -eq 1 ]; then
      log "DRY-RUN create placeholder model pins: $pins"
    else
      printf '{\n  "models": []\n}\n' > "$pins"
      chmod 0644 "$pins"
      log "CREATE config stub: $pins"
    fi
  else
    log "KEEP config: $pins"
  fi

  if should_write "$models"; then
    if [ "$DRY_RUN" -eq 1 ]; then
      log "DRY-RUN create placeholder tokenizer models config: $models"
    else
      printf '{\n  "models": []\n}\n' > "$models"
      chmod 0644 "$models"
      log "CREATE config stub: $models"
    fi
  else
    log "KEEP config: $models"
  fi

  if should_write "$restic_env"; then
    if [ "$DRY_RUN" -eq 1 ]; then
      log "DRY-RUN create restic env template: $restic_env"
    else
      cat > "$restic_env" <<EOF
# Off-host encrypted backup configuration for Cordova staging (restic 0.20.0)
RESTIC_REPOSITORY=${RESTIC_REPO}
RESTIC_PASSWORD_FILE=${SECRETS_DIR}/restic_password
# For S3/B2/MinIO backends, export credentials outside git (e.g. root-owned 0600 env file):
# AWS_ACCESS_KEY_ID=replace-me
# AWS_SECRET_ACCESS_KEY=replace-me
# AWS_DEFAULT_REGION=us-east-1
EOF
      chmod 0600 "$restic_env"
      log "CREATE restic config (0600): $restic_env"
    fi
  else
    log "KEEP restic config: $restic_env"
  fi

  if should_write "$restic_init"; then
    if [ "$DRY_RUN" -eq 1 ]; then
      log "DRY-RUN create restic init helper: $restic_init"
    else
      cat > "$restic_init" <<'EOF'
#!/usr/bin/env bash
set -euo pipefail
SCRIPT_DIR="$(cd "$(dirname "${BASH_SOURCE[0]}")" && pwd)"
ENV_FILE="${1:-$SCRIPT_DIR/restic.env}"
# shellcheck disable=SC1090
source "$ENV_FILE"
: "${RESTIC_REPOSITORY:?RESTIC_REPOSITORY required}"
: "${RESTIC_PASSWORD_FILE:?RESTIC_PASSWORD_FILE required}"
if [[ "$RESTIC_REPOSITORY" == *"backup-bucket.example.invalid"* ]]; then
  printf 'FAIL: replace placeholder RESTIC_REPOSITORY in %s before running restic init\n' "$ENV_FILE" >&2
  exit 1
fi
if restic cat config >/dev/null 2>&1; then
  printf 'OK: restic repository already initialized (%s)\n' "$RESTIC_REPOSITORY"
  exit 0
fi
restic init
printf 'PASS: initialized restic repository (%s)\n' "$RESTIC_REPOSITORY"
EOF
      chmod 0700 "$restic_init"
      log "CREATE restic init helper (0700): $restic_init"
    fi
  else
    log "KEEP restic init helper: $restic_init"
  fi
}

write_env_file() {
  if ! should_write "$ENV_FILE"; then
    log "KEEP .env: $ENV_FILE"
    return 0
  fi
  if [ "$DRY_RUN" -eq 1 ]; then
    log "DRY-RUN render staging .env (MONERO_NETWORK=$MONERO_NET, 0600): $ENV_FILE"
    return 0
  fi

  local cluster_id
  cluster_id="$(gen_cluster_id)"

  cat > "$ENV_FILE" <<EOF
# Cordova v1 Staging Environment (generated by scripts/init-staging-secrets.sh)
# role=${HOST_ROLE}
# NEVER switch MONERO_NETWORK to mainnet without completing all RC/staging gates.
MONERO_NETWORK=${MONERO_NET}
DEV_MODE=0
DEV_INSECURE_COOKIES=0
PUBLIC_ORIGIN=https://${PUBLIC_HOST}

# Release image pinning (replace with verified @sha256 digests from images.yml)
GHCR_REGISTRY=ghcr.io/replace-org
CORDOVA_IMAGE_SHA256=0000000000000000000000000000000000000000000000000000000000000000
CORDOVA_SERVER_SHA256=0000000000000000000000000000000000000000000000000000000000000000
CORDOVA_TOKENIZER_SHA256=0000000000000000000000000000000000000000000000000000000000000000
CORDOVA_FRONTEND_SHA256=0000000000000000000000000000000000000000000000000000000000000000
CORDOVA_NGINX_SHA256=0000000000000000000000000000000000000000000000000000000000000000
CORDOVA_BACKUP_SHA256=0000000000000000000000000000000000000000000000000000000000000000

# Host mount paths
CORDOVA_SECRETS_DIR=${SECRETS_DIR}
CORDOVA_CONFIG_DIR=${CONFIG_DIR}
CORDOVA_MODELS_DIR=${OUT_ABS}/models
REDIS_TLS_DIR=${REDIS_TLS_DIR}
REDIS_ACL_FILE=${ACL_FILE}
KAFKA_TLS_DIR=${KAFKA_TLS_DIR}
NGINX_TLS_DIR=${NGINX_TLS_DIR}

# Redis (mTLS + ACL)
REDIS_ADDR=redis:6379
REDIS_REQUIRE_REPLICA=1
REDIS_REPLICA_BIND_IP=${PRIMARY_IP:-127.0.0.1}
REDIS_PRIMARY_HOST=${PRIMARY_HOST}
REDIS_PRIMARY_PORT=6379
REDIS_USERNAME_SERVER=cordova-server
REDIS_PASSWORD_SERVER_FILE=/run/secrets/redis_password_server
REDIS_USERNAME_PAYMENTS=cordova-payments
REDIS_PASSWORD_PAYMENTS_FILE=/run/secrets/redis_password_payments
REDIS_USERNAME_PUBLISHER=cordova-publisher
REDIS_PASSWORD_PUBLISHER_FILE=/run/secrets/redis_password_publisher
REDIS_USERNAME_RANKER=cordova-ranker
REDIS_PASSWORD_RANKER_FILE=/run/secrets/redis_password_ranker
REDIS_USERNAME_PROJECTIONS=cordova-projections
REDIS_PASSWORD_PROJECTIONS_FILE=/run/secrets/redis_password_projections
REDIS_USERNAME_BACKUP=cordova-backup
REDIS_PASSWORD_BACKUP_FILE=/run/secrets/redis_password_backup

# Kafka 4.0 KRaft (SASL_SSL SCRAM-SHA-256 + mTLS via FileConfigProvider)
CLUSTER_ID=${cluster_id}
KAFKA_BROKERS=kafka:9092,kafka-2:9092,kafka-3:9092
KAFKA_SASL_USER=cordova-publisher
KAFKA_SASL_PASSWORD_FILE=/run/secrets/kafka_sasl_password
KAFKA_SASL_USER_RANKER=cordova-ranker
KAFKA_SASL_PASSWORD_RANKER_FILE=/run/secrets/kafka_sasl_password_ranker
KAFKA_SASL_USER_PROJECTIONS=cordova-projections
KAFKA_SASL_PASSWORD_PROJECTIONS_FILE=/run/secrets/kafka_sasl_password_projections
KAFKA_TLS_CA=/etc/kafka/certs/ca.crt
KAFKA_TLS_CERT=/etc/kafka/certs/client.crt
KAFKA_TLS_KEY=/etc/kafka/certs/client.key

# Tokenizer & Gateway secrets
CATALOG_VERSION=00000000-0000-4000-8000-000000000001
LLAMA_SERVER_BIN=/usr/local/bin/llama-server
TOKENIZER_URL=http://tokenizer:8090
TOKENIZER_SECRET_FILE=/run/secrets/tokenizer_secret
TOKENIZER_MODEL_PINS_FILE=/etc/cordova/model-pins.json
TOKENIZER_MODELS_CONFIG=/etc/cordova/tokenizer-models.json
API_KEY_PEPPER_FILE=/run/secrets/api_key_pepper
NODE_SECRET_MASTER_KEY_FILE=/run/secrets/node_secret_master_key
NODE_JWT_PRIVATE_KEY_FILE=/run/secrets/node_jwt_private_key

# Payments (stagenet only)
MONERO_WALLET_RPC=http://monero-wallet-rpc:18082
MONERO_WALLET_RPC_USER=cordova-wallet-rpc
MONERO_WALLET_RPC_PASS_FILE=/run/secrets/monero_wallet_rpc_pass
PAYMENTS_METADATA_KEY_ID=k1
PAYMENTS_METADATA_KEY_FILE=/run/secrets/payments_metadata_key
PAYMENTS_LOCK_FILE=/var/run/cordova/payments.lock
PAYMENTS_ESTIMATED_FEE_PICONERO=50000000
COLD_ATTESTATION_FILE=/etc/cordova/cold-attestation.json
COLD_ATTESTATION_PUBKEY_HEX=replace-with-64-hex-chars-ed25519-pubkey

# Off-host backup (restic)
RESTIC_REPOSITORY=${RESTIC_REPO}
RESTIC_PASSWORD_FILE=/run/secrets/restic_password
BACKUP_INTERVAL_SECONDS=600
EOF
  chmod 0600 "$ENV_FILE"
  log "CREATE .env (0600, MONERO_NETWORK=$MONERO_NET): $ENV_FILE"
}

handle_host_hardening() {
  log ""
  log "=== Host Hardening (swap off + core dumps disabled) ==="
  if [ "$APPLY_HARDENING" -eq 0 ] || [ "$DRY_RUN" -eq 1 ]; then
    log "Planned/recommended Linux commands (re-run with --apply-host-hardening as root):"
    log "  1. swapoff -a"
    log "  2. Comment out active swap lines in /etc/fstab"
    log "  3. Write /etc/security/limits.d/99-cordova-no-core.conf (* hard core 0, * soft core 0)"
    log "  4. Write /etc/sysctl.d/99-cordova-hardening.conf (fs.suid_dumpable = 0, kernel.core_pattern = |/bin/false)"
    log "  5. sysctl --system"
    return 0
  fi

  [ "$(uname -s)" = "Linux" ] || die "--apply-host-hardening is supported only on Linux hosts"
  [ "$(id -u)" -eq 0 ] || die "--apply-host-hardening requires root privileges (uid=0)"

  swapoff -a
  if [ -f /etc/fstab ]; then
    python3 - <<'PY'
with open("/etc/fstab", "r", encoding="utf-8") as f:
    lines = f.readlines()
out = []
for line in lines:
    stripped = line.strip()
    if stripped and not stripped.startswith("#"):
        parts = stripped.split()
        if len(parts) >= 3 and parts[2] == "swap":
            out.append("# disabled by init-staging-secrets.sh: " + line)
            continue
    out.append(line)
with open("/etc/fstab", "w", encoding="utf-8") as f:
    f.writelines(out)
PY
  fi

  mkdir -p /etc/security/limits.d /etc/sysctl.d
  cat > /etc/security/limits.d/99-cordova-no-core.conf <<'EOF'
* soft core 0
* hard core 0
EOF
  cat > /etc/sysctl.d/99-cordova-hardening.conf <<'EOF'
fs.suid_dumpable = 0
kernel.core_pattern = |/bin/false
EOF
  chmod 0644 /etc/security/limits.d/99-cordova-no-core.conf /etc/sysctl.d/99-cordova-hardening.conf
  sysctl --system >/dev/null
  log "PASS: host hardening applied (swap disabled, core dumps disabled)"
}

# Create directories
if [ "$DRY_RUN" -eq 0 ]; then
  WORK_DIR="$(mktemp -d "${TMPDIR:-/tmp}/cordova-bootstrap-XXXXXX")"
  mkdir -p "$SECRETS_DIR" "$REDIS_DIR" "$REDIS_TLS_DIR/clients"
  if [ "$HOST_ROLE" = "primary" ] || [ "$HOST_ROLE" = "both" ]; then
    mkdir -p "$CONFIG_DIR" "$KAFKA_TLS_DIR/clients" "$NGINX_TLS_DIR" "$OUT_ABS/models"
  fi
  chmod 0700 "$OUT_ABS" "$SECRETS_DIR" "$REDIS_DIR" "$REDIS_TLS_DIR" "$REDIS_TLS_DIR/clients"
  if [ "$HOST_ROLE" = "primary" ] || [ "$HOST_ROLE" = "both" ]; then
    chmod 0700 "$CONFIG_DIR" "$KAFKA_TLS_DIR" "$KAFKA_TLS_DIR/clients" "$NGINX_TLS_DIR"
  fi
else
  log "DRY-RUN mode enabled; no files will be written."
fi

log "=== Cordova Staging Bootstrap (role=$HOST_ROLE, network=$MONERO_NET, out=$OUT_ABS) ==="

# 1. Secrets required by role
if [ "$HOST_ROLE" = "primary" ] || [ "$HOST_ROLE" = "both" ]; then
  write_secret_hex "$SECRETS_DIR/redis_password_server" 24
  write_secret_hex "$SECRETS_DIR/redis_password_payments" 24
  write_secret_hex "$SECRETS_DIR/redis_password_publisher" 24
  write_secret_hex "$SECRETS_DIR/redis_password_ranker" 24
  write_secret_hex "$SECRETS_DIR/redis_password_projections" 24
  write_secret_hex "$SECRETS_DIR/redis_password_replica" 24
  write_secret_hex "$SECRETS_DIR/redis_password_backup" 24
  write_secret_hex "$SECRETS_DIR/kafka_broker_password" 24
  write_secret_hex "$SECRETS_DIR/kafka_sasl_password" 24
  write_secret_hex "$SECRETS_DIR/kafka_sasl_password_ranker" 24
  write_secret_hex "$SECRETS_DIR/kafka_sasl_password_projections" 24
  write_secret_hex "$SECRETS_DIR/kafka_keystore_password" 24
  write_secret_hex "$SECRETS_DIR/kafka_truststore_password" 24
  write_secret_hex "$SECRETS_DIR/tokenizer_secret" 32
  write_secret_hex "$SECRETS_DIR/api_key_pepper" 32
  write_secret_hex "$SECRETS_DIR/node_secret_master_key" 32
  write_ed25519_pem "$SECRETS_DIR/node_jwt_private_key"
  write_secret_hex "$SECRETS_DIR/monero_wallet_rpc_pass" 24
  write_monero_rpc_conf
  write_secret_hex "$SECRETS_DIR/payments_metadata_key" 32
  write_secret_hex "$SECRETS_DIR/restic_password" 24
  if should_write "$SECRETS_DIR/alertmanager_webhook_url"; then
    if [ "$DRY_RUN" -eq 1 ]; then
      log "DRY-RUN write placeholder secret (0600): $SECRETS_DIR/alertmanager_webhook_url"
    else
      printf '%s\n' 'https://alerts.example.invalid/cordova-webhook-unconfigured' > "$SECRETS_DIR/alertmanager_webhook_url"
      chmod 0600 "$SECRETS_DIR/alertmanager_webhook_url"
      log "CREATE placeholder secret (0600): $SECRETS_DIR/alertmanager_webhook_url"
    fi
  else
    log "KEEP secret: $SECRETS_DIR/alertmanager_webhook_url"
  fi
else
  # Replica role still needs its replication/ACL secret (copy real value from primary in 2-host setup)
  write_secret_hex "$SECRETS_DIR/redis_password_server" 24
  write_secret_hex "$SECRETS_DIR/redis_password_payments" 24
  write_secret_hex "$SECRETS_DIR/redis_password_publisher" 24
  write_secret_hex "$SECRETS_DIR/redis_password_ranker" 24
  write_secret_hex "$SECRETS_DIR/redis_password_projections" 24
  write_secret_hex "$SECRETS_DIR/redis_password_replica" 24
  write_secret_hex "$SECRETS_DIR/redis_password_backup" 24
fi

# 2. Redis mTLS PKI
if [ -n "$CA_DIR" ] && [ "$DRY_RUN" -eq 0 ]; then
  if ! { [ -s "$CA_DIR/ca.crt" ] && [ -s "$CA_DIR/ca.key" ]; }; then
    die "--ca-dir must contain ca.crt and ca.key"
  fi
  if should_write "$REDIS_TLS_DIR/ca.crt"; then
    cp "$CA_DIR/ca.crt" "$REDIS_TLS_DIR/ca.crt"
    chmod 0644 "$REDIS_TLS_DIR/ca.crt"
  fi
  if should_write "$REDIS_TLS_DIR/ca.key"; then
    cp "$CA_DIR/ca.key" "$REDIS_TLS_DIR/ca.key"
    chmod 0600 "$REDIS_TLS_DIR/ca.key"
  fi
else
  gen_ca "$REDIS_TLS_DIR" "Cordova Staging Redis CA"
fi

REDIS_PRIMARY_SANS=("DNS:redis" "DNS:localhost" "IP:127.0.0.1")
if [ "$PRIMARY_HOST" != "redis" ]; then
  REDIS_PRIMARY_SANS+=("DNS:${PRIMARY_HOST}")
fi
if [ -n "$PRIMARY_IP" ]; then
  REDIS_PRIMARY_SANS+=("IP:${PRIMARY_IP}")
fi

REDIS_REPLICA_SANS=("DNS:redis-replica" "DNS:localhost" "IP:127.0.0.1")
if [ "$REPLICA_HOST" != "redis-replica" ]; then
  REDIS_REPLICA_SANS+=("DNS:${REPLICA_HOST}")
fi
if [ -n "$REPLICA_IP" ]; then
  REDIS_REPLICA_SANS+=("IP:${REPLICA_IP}")
fi

if [ "$HOST_ROLE" = "primary" ] || [ "$HOST_ROLE" = "both" ]; then
  gen_leaf_cert "$REDIS_TLS_DIR" "redis" "redis" "serverAuth,clientAuth" "${REDIS_PRIMARY_SANS[@]}"
  for rsvc in server payments publisher ranker projections backup redis-healthcheck; do
    gen_leaf_cert "$REDIS_TLS_DIR" "clients/${rsvc}" "cordova-redis-${rsvc}" "clientAuth" "DNS:cordova-redis-${rsvc}"
  done
  if [ "$DRY_RUN" -eq 0 ] && should_write "$SECRETS_DIR/redis_password_server_redis"; then
    cp "$SECRETS_DIR/redis_password_server" "$SECRETS_DIR/redis_password_server_redis"
    chmod 0600 "$SECRETS_DIR/redis_password_server_redis"
    log "CREATE secret copy (0600, redis UID 999): $SECRETS_DIR/redis_password_server_redis"
  fi
fi
if [ "$HOST_ROLE" = "replica" ] || [ "$HOST_ROLE" = "both" ]; then
  gen_leaf_cert "$REDIS_TLS_DIR" "replica" "redis-replica" "serverAuth,clientAuth" "${REDIS_REPLICA_SANS[@]}"
fi

# 3. Render Redis ACL
render_redis_acl

# 4. Kafka mTLS + PKCS#12 + JAAS (primary/both)
if [ "$HOST_ROLE" = "primary" ] || [ "$HOST_ROLE" = "both" ]; then
  gen_ca "$KAFKA_TLS_DIR" "Cordova Staging Kafka CA"
  KAFKA_SANS=("DNS:kafka" "DNS:kafka-2" "DNS:kafka-3" "DNS:localhost" "IP:127.0.0.1")
  if [ -n "$PRIMARY_IP" ]; then
    KAFKA_SANS+=("IP:${PRIMARY_IP}")
  fi
  if [ "${#KAFKA_EXTRA_SANS[@]}" -gt 0 ]; then
    KAFKA_SANS+=("${KAFKA_EXTRA_SANS[@]}")
  fi
  gen_leaf_cert "$KAFKA_TLS_DIR" "broker" "kafka" "serverAuth,clientAuth" "${KAFKA_SANS[@]}"
  for ksvc in server event-publisher ranker projections; do
    gen_leaf_cert "$KAFKA_TLS_DIR" "clients/${ksvc}" "cordova-kafka-${ksvc}" "clientAuth" "DNS:cordova-kafka-${ksvc}"
  done
  gen_kafka_stores
  write_kafka_jaas

  # 5. Nginx TLS (staging self-signed; replace server.{crt,key} with ACME/Let's Encrypt certs when public DNS exists)
  gen_ca "$NGINX_TLS_DIR" "Cordova Staging Edge CA"
  NGINX_SANS=("DNS:${PUBLIC_HOST}" "DNS:localhost" "IP:127.0.0.1")
  if [ -n "$PRIMARY_IP" ]; then
    NGINX_SANS+=("IP:${PRIMARY_IP}")
  fi
  gen_leaf_cert "$NGINX_TLS_DIR" "server" "$PUBLIC_HOST" "serverAuth" "${NGINX_SANS[@]}"

  # 6. Config stubs + restic helper
  write_config_stubs
fi

# 7. Staging .env
write_env_file

# 8. Per-service file ownership on Linux when running as root (avoids 0600 cross-UID EACCES)
if [ "$DRY_RUN" -eq 0 ] && [ "$(uname -s)" = "Linux" ] && [ "$(id -u)" -eq 0 ]; then
  chown 999:999 "$ACL_FILE" "$REDIS_TLS_DIR/redis.key" "$REDIS_TLS_DIR/clients/redis-healthcheck.key" "$SECRETS_DIR/redis_password_server_redis" 2>/dev/null || true
  if [ "$HOST_ROLE" = "primary" ] || [ "$HOST_ROLE" = "both" ]; then
    chown 1000:1000 "$KAFKA_TLS_DIR/broker.key" "$KAFKA_TLS_DIR/kafka.keystore.p12" "$KAFKA_TLS_DIR/kafka.truststore.p12" "$KAFKA_TLS_DIR/kafka_creds.properties" "$KAFKA_TLS_DIR/kafka_jaas.conf" "$SECRETS_DIR/monero-wallet-rpc.conf" 2>/dev/null || true
    chown 101:101 "$NGINX_TLS_DIR/server.key" 2>/dev/null || true
    chown 65534:65534 "$SECRETS_DIR/alertmanager_webhook_url" 2>/dev/null || true
    for ksvc in server event-publisher ranker projections; do
      chown 10001:10001 "$KAFKA_TLS_DIR/clients/${ksvc}.key" 2>/dev/null || true
    done
    for rsvc in server payments publisher ranker projections backup; do
      chown 10001:10001 "$REDIS_TLS_DIR/clients/${rsvc}.key" 2>/dev/null || true
    done
    for sfile in redis_password_server redis_password_payments redis_password_publisher redis_password_ranker redis_password_projections redis_password_backup kafka_sasl_password kafka_sasl_password_ranker kafka_sasl_password_projections tokenizer_secret api_key_pepper node_secret_master_key node_jwt_private_key monero_wallet_rpc_pass payments_metadata_key restic_password; do
      chown 10001:10001 "$SECRETS_DIR/$sfile" 2>/dev/null || true
    done
  fi
  log "PASS: applied per-service UID ownership (999 redis, 1000 kafka/monero, 101 nginx, 10001 cordova)"
fi

# 9. Host hardening (print-only unless --apply-host-hardening as root on Linux)
handle_host_hardening

log ""
log "=== Operator Notes ==="
log "- Container UID ownership reminder for Linux bind mounts:"
log "    redis (999:999), kafka (1000:1000), monero-wallet-rpc (1000:1000),"
log "    nginx (101:101), alertmanager (65534:65534), server/payments/publisher/ranker/projections/backup (10001:10001)."
log "- Keep secrets/env/keys strictly outside git. Never set MONERO_NETWORK=mainnet on staging."
log "- Replace COLD_ATTESTATION_PUBKEY_HEX, GHCR_REGISTRY, CORDOVA_IMAGE_SHA256, LLAMA_SERVER_BIN, and RESTIC_REPOSITORY in $ENV_FILE before starting services."
log "- For Kafka SCRAM-SHA-256 users (cordova-broker, cordova-publisher, cordova-ranker, cordova-projections) and ACLs, see docs/staging-checklist.md."
log "PASS: init-staging-secrets completed (role=$HOST_ROLE, dry_run=$DRY_RUN)"
