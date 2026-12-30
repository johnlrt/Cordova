# Cordova v1 — Чек-лист готовности Staging-стенда

> **Инвариант безопасности:** `MONERO_NETWORK=mainnet` **строго запрещён** на staging-стенде до завершения всех гейтов (`R2`, `R3`, `I7`, `LOAD_DURATION=3600s`, 10m fuzz, RC-подписи). Везде используется исключительно `stagenet`.

Для живых гейтов M0 (GGUF / `llama-server` / Ed25519 `CatalogManifest`) и Monero Stagenet (`monerod` + `monero-wallet-rpc` + `make test-payments-stagenet`) см. отдельный ранбук: [docs/staging-m0-stagenet-runbook.md](staging-m0-stagenet-runbook.md).

---

## 1. Топология Staging (2 хоста: Host A primary + Host B replica)

| Хост | Роль | Сервисы / Compose-файлы | Внешние порты | Примечания |
| --- | --- | --- | --- | --- |
| **Host A (primary)** | Основной шлюз, брокер, БД, воркеры, платежи, мониторинг, бэкапы | `infra/compose.yaml` + `infra/compose.prod.yaml` (`--profile payments --profile ops`) | `443/tcp` (`nginx` -> `8443`) + внутренний wire/firewall порт `6379/tcp` **только** для Host B (Redis TLS replication) | Только `nginx` доступен из интернета. `server`, `tokenizer`, `payments`, `ranker`, `event-publisher`, `projections`, `kafka` (`1..3`), `redis`, `monerod`, `monero-wallet-rpc`, `prometheus`, `alertmanager`, `backup` находятся во внутренних сетях. |
| **Host B (replica)** | Off-host Redis 7.4 replica (`M5 / I3`) + цель проверки `REDIS_REQUIRE_REPLICA=1` | `infra/compose.replica.yaml` | Нет публичных портов (только приватный канал к Host A `6379/tcp`) | `replica-read-only yes`, `replica-serve-stale-data no`, `min-replicas-to-write 1`, `min-replicas-max-lag 5`, `--tls-replication yes`, `--tls-auth-clients yes`, `--masteruser cordova-replica`. |

> **Проверка `compose.prod.yaml`:** в `infra/compose.prod.yaml:351,364` восстановлен явный флаг `--stagenet` для `monero-wallet-rpc` и `monerod`; перед стартом всё равно убеждайтесь через `docker compose config`, что `--stagenet` присутствует (никогда не запускайте staging без `--stagenet`).

### 1.1 Пошаговый bootstrap секретов, mTLS PKI, ACL, JAAS и `.env`

Скрипт [scripts/init-staging-secrets.sh](../scripts/init-staging-secrets.sh) идемпотентен, работает с `umask 077`, выставляет права `0600` на все секреты/ключи/`users.acl`/`kafka_jaas.conf`, не печатает секреты в stdout и жёстко отклоняет `--network mainnet`.

1. **Предварительный просмотр (dry-run, без записи файлов):**
   ```bash
   bash scripts/init-staging-secrets.sh \
     --output-dir /opt/cordova/staging-state \
     --host-role both \
     --primary-host redis-a.internal \
     --primary-ip 10.10.0.10 \
     --replica-host redis-b.internal \
     --replica-ip 10.10.0.11 \
     --public-host staging.cordova.example.org \
     --network stagenet \
     --dry-run
   ```

2. **Генерация на Host A (рекомендуется `--host-role both`, чтобы один CA подписал и `redis.crt`, и `replica.crt`):**
   ```bash
   bash scripts/init-staging-secrets.sh \
     --output-dir /opt/cordova/staging-state \
     --host-role both \
     --primary-host redis-a.internal \
     --primary-ip 10.10.0.10 \
     --replica-host redis-b.internal \
     --replica-ip 10.10.0.11 \
     --public-host staging.cordova.example.org \
     --network stagenet \
     --restic-repo "s3:https://<endpoint>/<bucket>/cordova-staging"
   ```
   При необходимости добавьте дополнительные SAN для Kafka (например, внешние DNS/IP брокеров) повторяемым флагом `--kafka-san DNS:...` / `--kafka-san IP:...`.

   Сгенерированная структура (всё хранится **строго вне git**):
   - `.env` — переменные окружения для `compose.prod.yaml` / `compose.replica.yaml`, включая `MONERO_NETWORK=stagenet` и общий 22-символьный `CLUSTER_ID`.
   - `secrets/*` (`0600`): `redis_password_{server,payments,workers,replica,backup}`, `kafka_broker_password`, `kafka_sasl_password` (`cordova-publisher`), `kafka_sasl_password_{ranker,projections}`, `kafka_keystore_password`, `kafka_truststore_password`, `tokenizer_secret`, `api_key_pepper`, `node_secret_master_key`, `node_jwt_private_key` (Ed25519 PKCS#8 PEM), `monero_wallet_rpc_pass`, `monero-wallet-rpc.conf`, `payments_metadata_key` (32B hex), `restic_password`.
   - `tls/redis/`: `ca.{crt,key}`, `redis.{crt,key}`, `client.{crt,key}`, `replica.{crt,key}`.
   - `tls/kafka/`: `ca.{crt,key}`, `broker.{crt,key}`, `client.{crt,key}`, `kafka.keystore.p12`, `kafka.truststore.p12`, `kafka_keystore_creds`, `kafka_key_creds`, `kafka_truststore_creds` (без trailing CRLF; монтируются в брокеры как `/etc/kafka/secrets:ro`, а в Go-клиенты монтируется только `ca.crt` как `/etc/kafka/certs/ca.crt:ro`), `kafka_jaas.conf`.
   - `tls/nginx/`: `ca.{crt,key}`, `server.{crt,key}` (для публичного DNS замените `server.crt`/`server.key` на сертификаты ACME / Let's Encrypt).
   - `redis/users.acl` (`0600`): отрендеренный из `infra/redis/acl.template` без плейсхолдеров `${...}`.
   - `config/`: `model-pins.json`, `tokenizer-models.json` (заглушки `{"models": []}` до Gate 1), `restic.env`, `restic-init.sh`.

   > **Важно про PKCS#12 truststore:** при наличии `keytool` (или кэшированного образа `apache/kafka:4.0.0`) скрипт создаёт JVM-совместимый `kafka.truststore.p12` через `keytool -importcert -trustcacerts`. Если был использован OpenSSL fallback, пересоздайте truststore через `keytool` на Linux-хосте.

3. **Перенос комплекта реплики на Host B** (через защищённый канал `scp`/`rsync`, не через git):
   - Скопируйте `tls/redis/{ca.crt,replica.crt,replica.key}`, `redis/users.acl`, `secrets/redis_password_replica`, а также создайте `.env` на Host B с `--host-role replica` (либо скопируйте `.env` и укажите `REDIS_PRIMARY_HOST=<IP/DNS Host A>`).

4. **Права UID/GID на Linux bind-mount** (все контейнеры работают non-root с `read_only: true` и `cap_drop: [ALL]`):
   - `redis` / `redis-replica`: `999:999`
   - `kafka`, `kafka-2`, `kafka-3`: `1000:1000`
   - `monero-wallet-rpc`, `monerod`: `1000:1000`
   - `nginx`, `frontend`: `101:101`
   - `server`, `tokenizer`, `payments`, `ranker`, `event-publisher`, `projections`, `backup`: `10001:10001`
   - *Примечание:* при общем bind-mount `/run/secrets` между разными UID настройте либо per-UID каталоги/файлы секретов, либо групповой доступ `0640` (никогда не `0644`/`0777`).

5. **Замена плейсхолдеров в `.env` перед запуском:**
   - `GHCR_REGISTRY` — реальный registry из `vars.GHCR_REGISTRY` (см. раздел 2).
   - `CORDOVA_IMAGE_SHA256` (или per-service `CORDOVA_{SERVER,FRONTEND,BACKUP,NGINX}_SHA256`) — проверенные `@sha256` дайджесты из артефакта `oci-sboms-and-digests` (`release-digests.json`).
   - `LLAMA_SERVER_BIN` — путь к pinned `llama-server` внутри контейнера/монтированного тома `tokenizer` (требуется при `DEV_MODE=0`, см. `infra/compose.prod.yaml:46`).
   - `COLD_ATTESTATION_PUBKEY_HEX` — 64 hex-символа **offline** Ed25519 публичного ключа cold-treasury аттестации (приватный ключ на staging-хост не кладётся).
   - `RESTIC_REPOSITORY` — реальный off-host bucket/repo (вместо `backup-bucket.example.invalid`).

6. **Hardening хостов (swap off + отключение core dumps):**
   Проверьте список команд в выводе скрипта и примените на Host A и Host B от `root`:
   ```bash
   sudo bash scripts/init-staging-secrets.sh --output-dir /opt/cordova/staging-state --apply-host-hardening
   ```
   Скрипт выполнит `swapoff -a`, закомментирует `swap`-записи в `/etc/fstab`, создаст `/etc/security/limits.d/99-cordova-no-core.conf` (`* soft/hard core 0`), `/etc/sysctl.d/99-cordova-hardening.conf` (`fs.suid_dumpable = 0`, `kernel.core_pattern = |/bin/false`) и применит `sysctl --system`.

7. **Инициализация off-host `restic`-репозитория:**
   ```bash
   # Заполните AWS_ACCESS_KEY_ID / AWS_SECRET_ACCESS_KEY / AWS_DEFAULT_REGION (или RESTIC_REST_*) в config/restic.env
   bash /opt/cordova/staging-state/config/restic-init.sh
   ```

8. **Валидация манифестов Compose перед стартом:**
   ```bash
   docker compose --env-file /opt/cordova/staging-state/.env \
     -f infra/compose.yaml -f infra/compose.prod.yaml config -q
   docker compose --env-file /opt/cordova/staging-state/.env \
     -f infra/compose.replica.yaml config -q
   ```

9. **Регистрация SCRAM-SHA-256 пользователей, топиков и ACL в Kafka 4.0 KRaft** (строго по `infra/kafka/acl-plan.json` и `infra/kafka/topics.json`):
   > **Bootstrap `StandardAuthorizer` и синхронизация consumer group:** `infra/kafka/acl-plan.json` синхронизирован с фактическими группами `ranker-v1` и `projections-v1` (`server/cmd/ranker/main.go:90`, `server/cmd/projections/main.go:80`). Так как `StandardAuthorizer` по умолчанию возвращает `DENIED` (`super.users=`), на этапе bootstrap задайте в конфигурации брокера `KAFKA_SUPER_USERS: "User:cordova-broker"` (или эквивалент `super.users=User:cordova-broker` в `server.properties`), а для первичного создания SCRAM-учётки `cordova-broker` используйте `--bootstrap-controller` или `kafka-storage.sh format --add-scram` (см. [infra/kafka/broker.properties](../infra/kafka/broker.properties)). После этого все остальные команды выполняются через `admin.properties` от имени `User:cordova-broker`:

   ```bash
   ENV_FILE=/opt/cordova/staging-state/.env
   SECRETS_DIR=/opt/cordova/staging-state/secrets
   COMPOSE="docker compose --env-file ${ENV_FILE} -f infra/compose.yaml -f infra/compose.prod.yaml"

   # Временный client.properties для admin (SASL_SSL SCRAM-SHA-256, User:cordova-broker) внутри контейнера kafka
   BROKER_PW="$(tr -d '\r\n' < "${SECRETS_DIR}/kafka_broker_password")"
   PUB_PW="$(tr -d '\r\n' < "${SECRETS_DIR}/kafka_sasl_password")"
   RANK_PW="$(tr -d '\r\n' < "${SECRETS_DIR}/kafka_sasl_password_ranker")"
   PROJ_PW="$(tr -d '\r\n' < "${SECRETS_DIR}/kafka_sasl_password_projections")"
   TS_PW="$(tr -d '\r\n' < /opt/cordova/staging-state/tls/kafka/kafka_truststore_creds)"

   $COMPOSE exec -T kafka sh -c "umask 077 && cat > /tmp/admin.properties <<EOF
   security.protocol=SASL_SSL
   sasl.mechanism=SCRAM-SHA-256
   sasl.jaas.config=org.apache.kafka.common.security.scram.ScramLoginModule required username=\"cordova-broker\" password=\"${BROKER_PW}\";
   ssl.truststore.location=/etc/kafka/secrets/kafka.truststore.p12
   ssl.truststore.type=PKCS12
   ssl.truststore.password=${TS_PW}
   EOF"

   # 1) Создать SCRAM-SHA-256 пользователей (cordova-broker, cordova-publisher, cordova-ranker, cordova-projections)
   for pair in \
     "cordova-broker:${BROKER_PW}" \
     "cordova-publisher:${PUB_PW}" \
     "cordova-ranker:${RANK_PW}" \
     "cordova-projections:${PROJ_PW}"; do
     USER="${pair%%:*}"
     PASS="${pair#*:}"
     $COMPOSE exec -T kafka /opt/kafka/bin/kafka-configs.sh \
       --bootstrap-server kafka:9092 --command-config /tmp/admin.properties \
       --alter --entity-type users --entity-name "${USER}" \
       --add-config "SCRAM-SHA-256=[password=${PASS}]"
   done

   # 2) Создать 4 топика из infra/kafka/topics.json (prod_defaults: RF=3, min.insync.replicas=2)
   for spec in \
     "cordova.node.events.v1:12:delete:604800000" \
     "cordova.node.rank.v1:12:compact:604800000" \
     "cordova.account.usage.v1:12:delete:2592000000" \
     "cordova.events.dlq.v1:6:delete:604800000"; do
     IFS=':' read -r TOPIC PARTS POLICY RETENTION <<< "${spec}"
     $COMPOSE exec -T kafka /opt/kafka/bin/kafka-topics.sh \
       --bootstrap-server kafka:9092 --command-config /tmp/admin.properties \
       --create --if-not-exists --topic "${TOPIC}" \
       --partitions "${PARTS}" --replication-factor 3 \
       --config "cleanup.policy=${POLICY}" \
       --config "retention.ms=${RETENTION}" \
       --config "compression.type=zstd" \
       --config "min.insync.replicas=2"
   done

   # 3) Применить ACL из infra/kafka/acl-plan.json (User:cordova-{publisher,ranker,projections})
   ACLS="/opt/kafka/bin/kafka-acls.sh --bootstrap-server kafka:9092 --command-config /tmp/admin.properties --add"

   # User:cordova-publisher -> WRITE, DESCRIBE on node.events, account.usage, events.dlq
   for TOPIC in cordova.node.events.v1 cordova.account.usage.v1 cordova.events.dlq.v1; do
     $COMPOSE exec -T kafka $ACLS --allow-principal User:cordova-publisher \
       --operation WRITE --operation DESCRIBE --topic "${TOPIC}"
   done

   # User:cordova-ranker -> READ/DESCRIBE node.events; WRITE/DESCRIBE node.rank, events.dlq; READ group ranker-v1
   $COMPOSE exec -T kafka $ACLS --allow-principal User:cordova-ranker \
     --operation READ --operation DESCRIBE --topic cordova.node.events.v1
   for TOPIC in cordova.node.rank.v1 cordova.events.dlq.v1; do
     $COMPOSE exec -T kafka $ACLS --allow-principal User:cordova-ranker \
       --operation WRITE --operation DESCRIBE --topic "${TOPIC}"
   done
   $COMPOSE exec -T kafka $ACLS --allow-principal User:cordova-ranker \
     --operation READ --group ranker-v1

   # User:cordova-projections -> READ/DESCRIBE account.usage, node.rank; WRITE/DESCRIBE events.dlq; READ group projections-v1
   for TOPIC in cordova.account.usage.v1 cordova.node.rank.v1; do
     $COMPOSE exec -T kafka $ACLS --allow-principal User:cordova-projections \
       --operation READ --operation DESCRIBE --topic "${TOPIC}"
   done
   $COMPOSE exec -T kafka $ACLS --allow-principal User:cordova-projections \
     --operation WRITE --operation DESCRIBE --topic cordova.events.dlq.v1
   $COMPOSE exec -T kafka $ACLS --allow-principal User:cordova-projections \
     --operation READ --group projections-v1

   # Удалить временный admin.properties после завершения bootstrap
   $COMPOSE exec -T kafka rm -f /tmp/admin.properties
   ```

10. **ACME / Let's Encrypt для `nginx` (если домен публичный):**
    Выпустите сертификат (`certbot certonly --standalone` или DNS-01), скопируйте `fullchain.pem` -> `tls/nginx/server.crt` и `privkey.pem` -> `tls/nginx/server.key` (`chown 101:101`, `chmod 0600 server.key`) и настройте перезагрузку `nginx` после renewal.

---

## 2. Таблица всех GitHub Actions `vars.*` и `secrets.*`

Проверено по всем 7 файлам `.github/workflows/*.yml` (`10` уникальных записей: `2` переменных, `8` секретов; в `audit.yml`, `ci.yml`, `fuzz.yml`, `integration.yml` пользовательские `vars.*`/`secrets.*` не используются).

| Тип | Имя | Workflow:строка | Обязательность | Назначение |
| --- | --- | --- | --- | --- |
| `vars` | `vars.GHCR_REGISTRY` | `images.yml:39` | Обязательно на тегах `v*` (иначе `FAIL`) | Префикс OCI registry для push образов (`server`, `frontend`, `backup`, `nginx`), например `ghcr.io/<owner>` |
| `vars` | `vars.DEPLOY_DIR` | `deploy.yml:53` | Опционально (default `/opt/cordova`) | Рабочий каталог на целевом хосте, где лежат Compose-файлы и `.current-image-digest` |
| `secrets` | `secrets.COSIGN_KEY` | `images.yml:40` | Опционально (fallback на keyless OIDC `id-token: write`) | Приватный ключ Cosign для подписи и SBOM-аттестации OCI-образов (`--key env://COSIGN_KEY`) |
| `secrets` | `secrets.COSIGN_PASSWORD` | `images.yml:41` | Вместе с `COSIGN_KEY` | Пароль к зашифрованному приватному ключу `COSIGN_KEY` |
| `secrets` | `secrets.RELEASE_SIGNING_KEY` | `node-release.yml:140` | Обязательно на тегах `node-v*` (иначе `FAIL`) | Приватный ключ (OpenSSL `pkey`) для подписи `dist/SHA256SUMS` -> `dist/SHA256SUMS.sig` и генерации `RELEASE_PUBKEY.pem` |
| `secrets` | `secrets.DEPLOY_HOST` | `deploy.yml:49` | Обязательно для `deploy-immutable` | Хост/IP Host A (primary) для SSH-деплоя |
| `secrets` | `secrets.DEPLOY_USER` | `deploy.yml:50` | Обязательно для `deploy-immutable` | SSH-пользователь деплоя на Host A (с доступом к Docker и `DEPLOY_DIR`) |
| `secrets` | `secrets.DEPLOY_SSH_KEY` | `deploy.yml:51` | Обязательно для `deploy-immutable` | Приватный SSH-ключ (ed25519) для входа на `DEPLOY_HOST` |
| `secrets` | `secrets.DEPLOY_KNOWN_HOSTS` | `deploy.yml:52` | Обязательно для `deploy-immutable` | Закреплённый `known_hosts` для `StrictHostKeyChecking=yes` |
| `secrets` | `secrets.GITHUB_TOKEN` | `images.yml:42`, `node-release.yml:171` | Автоматический (GitHub) | Логин в GHCR (`packages: write`) и создание draft release (`contents: write` в `package-and-sign`) |

> Рекомендуется настроить GitHub Environments `staging` и `production-pilot` (используются в `deploy.yml:19,44`) с раздельными `DEPLOY_*` и required reviewers для `production-pilot`.

---

## 3. Верификация оповещений Alertmanager (`I7`)

В [infra/monitoring/alertmanager.yml](../infra/monitoring/alertmanager.yml) настроен receiver `cordova-ops-webhook`:
- URL: `http://alertmanager-webhook:8080/alerts` (сервис-приёмник в `compose*.yaml` не задан — оператор подключает свой webhook-адаптер в сети `ops`, например Slack/Matrix/Telegram/PagerDuty мост)
- `send_resolved: true`
- `group_wait: 30s`, `group_interval: 5m`, `repeat_interval: 4h` (для `severity: critical`: `repeat_interval: 15m`)

Порт `9093` не публикуется наружу (сеть `ops`, `internal: true`), поэтому команды выполняются из внутренней сети Compose:

1. **Проверить конфигурацию и здоровье Alertmanager:**
   ```bash
   docker compose --env-file /opt/cordova/staging-state/.env \
     -f infra/compose.yaml -f infra/compose.prod.yaml --profile ops \
     exec -T alertmanager sh -c 'amtool check-config /etc/alertmanager/alertmanager.yml && wget -qO- http://127.0.0.1:9093/-/healthy'
   ```

2. **Отправить синтетический `firing`-алерт в `/api/v2/alerts`:**
   ```bash
   STARTS_AT="$(date -u +%Y-%m-%dT%H:%M:%SZ)"
   ENDS_AT="$(date -u -d '+10 minutes' +%Y-%m-%dT%H:%M:%SZ)"
   docker compose --env-file /opt/cordova/staging-state/.env \
     -f infra/compose.yaml -f infra/compose.prod.yaml --profile ops \
     exec -T alertmanager wget -qO- \
       --header='Content-Type: application/json' \
       --post-data="[{\"labels\":{\"alertname\":\"CordovaSyntheticI7Test\",\"severity\":\"critical\",\"env\":\"staging\"},\"annotations\":{\"summary\":\"Synthetic I7 webhook verification\"},\"startsAt\":\"${STARTS_AT}\",\"endsAt\":\"${ENDS_AT}\"}]" \
       http://127.0.0.1:9093/api/v2/alerts
   ```

3. **Убедиться, что алерт активен и доставлен на webhook (`http://alertmanager-webhook:8080/alerts`):**
   - Подождать `>= 35s` (`group_wait: 30s`).
   - Проверить активные алерты в Alertmanager:
     ```bash
     docker compose --env-file /opt/cordova/staging-state/.env \
       -f infra/compose.yaml -f infra/compose.prod.yaml --profile ops \
       exec -T alertmanager wget -qO- 'http://127.0.0.1:9093/api/v2/alerts?filter=alertname%3DCordovaSyntheticI7Test'
     ```
   - Проверить в логах/чате приёмника `alertmanager-webhook`, что пришло событие `"status":"firing"` с `alertname="CordovaSyntheticI7Test"` и `severity="critical"`.

4. **Закрыть (`resolve`) синтетический алерт и подтвердить доставку `resolved`:**
   ```bash
   RESOLVED_AT="$(date -u +%Y-%m-%dT%H:%M:%SZ)"
   docker compose --env-file /opt/cordova/staging-state/.env \
     -f infra/compose.yaml -f infra/compose.prod.yaml --profile ops \
     exec -T alertmanager wget -qO- \
       --header='Content-Type: application/json' \
       --post-data="[{\"labels\":{\"alertname\":\"CordovaSyntheticI7Test\",\"severity\":\"critical\",\"env\":\"staging\"},\"annotations\":{\"summary\":\"Synthetic I7 webhook verification\"},\"startsAt\":\"${STARTS_AT}\",\"endsAt\":\"${RESOLVED_AT}\"}]" \
       http://127.0.0.1:9093/api/v2/alerts
   ```
   - Подождать `group_interval` (до 5 мин) и подтвердить получение `"status":"resolved"` в `alertmanager-webhook`.

> **Критерий PASS для `I7`:** webhook получил оба уведомления (`firing` и `resolved`) без ошибок доставки (`alertmanager_notifications_failed_total == 0`).

---

## 4. Операционный чек-лист

### (A) Действия СЕЙЧАС (до `git push`)

- [ ] Подготовить 2 Linux-хоста (Host A primary, Host B replica) с закрытым периметром (публичный доступ только `443/tcp` на Host A; `6379/tcp` между Host A и Host B только по приватной сети/VPN/firewall).
- [ ] Настроить GitHub Actions переменные и секреты из раздела 2: `vars.GHCR_REGISTRY`, `vars.DEPLOY_DIR` (при необходимости), `secrets.COSIGN_KEY` + `secrets.COSIGN_PASSWORD` (или подтвердить keyless OIDC), `secrets.RELEASE_SIGNING_KEY`, а также `DEPLOY_HOST`, `DEPLOY_USER`, `DEPLOY_SSH_KEY`, `DEPLOY_KNOWN_HOSTS` для окружения `staging`.
- [ ] Подготовить off-host хранилище для `restic` (S3/B2/MinIO) и сохранить credentials вне git.
- [ ] Сгенерировать **offline** Ed25519 keypair для cold treasury attestation (приватный ключ держать offline; публичный 64-hex сохранить для `COLD_ATTESTATION_PUBKEY_HEX`) и Ed25519 keypair для `CatalogManifest` (`CORDOVA_CATALOG_PUBKEY_HEX`).
- [ ] Запустить `scripts/init-staging-secrets.sh` на Host A (`--host-role both --network stagenet`), разнести артефакты реплики на Host B, проверить UID/GID ownership, применить `--apply-host-hardening` на обоих хостах и выполнить `restic-init.sh`.
- [ ] Проверить `scripts/config-check.sh`, `scripts/network-check.sh`, `docker compose ... config -q` (Host A и Host B) и убедиться, что в конфигах везде `MONERO_NETWORK=stagenet` и присутствует `--stagenet`.
- [ ] Дождаться завершения локального stress-test прогона (из параллельной ветки/чата) и убедиться, что `git status` не содержит секретов, `.env`, ключей, `.p12`, `users.acl` или нецелевых файлов.

### (B) Действия СРАЗУ ПОСЛЕ `git push` финального stress-test коммита

- [ ] Проверить зелёный проход всех job'ов в `CI` (`config-contracts-linters`, `server`, `node`, `frontend`, `audit-quick`, `smoke-and-edge`) и `Integration & Qualification` (`backend-redis-kafka`, `browser-wcag`).
- [ ] Поставить/продвинуть релизные теги (`v*` для `images.yml`, `node-v*` для `node-release.yml`) и дождаться:
  - публикации подписанных `@sha256` OCI-образов и `release-digests.json` в артефакте `oci-sboms-and-digests` (`images.yml`);
  - сборки и подписи `SHA256SUMS.sig` для `cordova-node` (включая macOS-раннеры) в `node-release.yml`.
- [ ] Подставить реальные `GHCR_REGISTRY` и `@sha256` дайджесты в `.env` на Host A и прогнать workflow `Deploy Staging & Production Pilot` (`deploy.yml`, `environment: staging`, `image_digest: sha256:...`).
- [ ] Поднять `redis-replica` на Host B (`infra/compose.replica.yaml`) и подтвердить `INFO replication` (`role:master`, `connected_slaves:1`) на Host A и успешные записи с `REDIS_REQUIRE_REPLICA=1`.
- [ ] Зарегистрировать SCRAM-SHA-256 пользователей, топики (`infra/kafka/topics.json`) и ACL (`infra/kafka/acl-plan.json`) в Kafka 4.0 KRaft.
- [ ] Выполнить живую проверку `I7` (раздел 3: `firing` -> webhook -> `resolved`).
- [ ] Пройти оба живых гейта из [docs/staging-m0-stagenet-runbook.md](staging-m0-stagenet-runbook.md): Gate 1 (`CORDOVA_TEST_GGUF` + pinned `llama-server` + подписанный `CatalogManifest`) и Gate 2 (синхронизированный `monerod --stagenet` + `MONERO_WALLET_RPC` + `make test-payments-stagenet` + сверка `diff = 0`).
- [ ] Провести `bash scripts/restore-drill.sh` против staging `restic`-репозитория и зафиксировать `RPO`/`RTO`.
- [ ] Выполнить `LOAD_DURATION=3600s make load-pilot` и 10m fuzz-прогоны (если ещё не закрыты в stress-test коммите) — **только после всех галочек** рассматривать вопрос о `production-pilot` и отдельном решении по `MONERO_NETWORK=mainnet`.
