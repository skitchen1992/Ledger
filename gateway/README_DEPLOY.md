# Развёртывание стенда на виртуальной машине

Чек-лист публикации `db + migrate + auth-migrate + ledger + auth + gateway` на любой ВМ с Linux.
Минимум: Ubuntu 22.04+ (или другой актуальный дистрибутив), 2 vCPU, 2 ГБ RAM,
1 публичный IP. Наружу открывается только порт Gateway `8080`: PostgreSQL
публикуется на `127.0.0.1` ВМ, gRPC Ledger и Auth доступны только в сети Compose.
Go и `make` на ВМ не нужны: образы собираются в Docker, миграции применяет
сервис `migrate`. Команды выполняются по порядку; `<VM_IP>` — публичный IP ВМ.

## 1. Подключение по SSH

```sh
ssh root@<VM_IP>
```

Для образов с отдельным пользователем — `ssh ubuntu@<VM_IP>`; команды ниже
используют `sudo` и работают в обоих случаях.

## 2. Обновление пакетов и установка Docker с Compose-плагином (Ubuntu)

Docker Engine и `docker-compose-plugin` ставятся из официального репозитория
Docker: в стандартных репозиториях Ubuntu плагина Compose может не быть, а
`docker-compose.yml` использует `healthcheck.start_interval` (Docker Engine 25+).

```sh
sudo apt update && sudo apt -y upgrade
sudo apt -y install ca-certificates curl git
sudo install -m 0755 -d /etc/apt/keyrings
sudo curl -fsSL https://download.docker.com/linux/ubuntu/gpg -o /etc/apt/keyrings/docker.asc
sudo chmod a+r /etc/apt/keyrings/docker.asc
echo "deb [arch=$(dpkg --print-architecture) signed-by=/etc/apt/keyrings/docker.asc] https://download.docker.com/linux/ubuntu $(. /etc/os-release && echo "${UBUNTU_CODENAME:-$VERSION_CODENAME}") stable" \
  | sudo tee /etc/apt/sources.list.d/docker.list > /dev/null
sudo apt update
sudo apt -y install docker-ce docker-ce-cli containerd.io docker-buildx-plugin docker-compose-plugin
sudo usermod -aG docker $USER   # опционально: docker без sudo после повторного входа
docker --version && docker compose version
```

Если пользователь не `root` и группа ещё не применилась, перезайдите по SSH
или добавляйте `sudo` перед `docker`.

## 3. Клонирование репозитория и подготовка окружения

```sh
git clone https://github.com/skitchen1992/Ledger.git cashapp && cd cashapp
cp .env.example .env
nano .env
```

Для приватного репозитория клонируйте по SSH (`git@github.com:skitchen1992/Ledger.git`)
с deploy-ключом ВМ или используйте персональный токен GitHub.

В `.env` замените как минимум пароль базы и согласуйте с ним `DATABASE_URL`
(без символов `@ : / ? # % $` — значения подставляются в URL без кодирования):

```sh
DB_PASS=<надёжный_пароль>
DATABASE_URL=postgres://postgres:<надёжный_пароль>@localhost:5432/cashapp?sslmode=disable
JWT_SECRET=<вывод openssl rand -hex 32>
```

`JWT_SECRET` обязателен: без него `docker compose` не запустит стенд. Сгенерируйте
его на ВМ (`openssl rand -hex 32`) и не используйте значения из примеров: кто знает
секрет, может выпустить себе токен. Остальные значения подходят как есть: Gateway
в Compose сам получает `LEDGER_ADDR=ledger:50051` и `AUTH_ADDR=auth:50052`,
Ledger и Auth — `DATABASE_URL` с хостом `db`.
`DB_USER`/`DB_PASS`/`DB_NAME` применяются только при создании пустого тома.

## 4. Открытие порта в фаерволе

Если UFW включён (сначала разрешите SSH, чтобы не потерять доступ):

```sh
sudo ufw status
sudo ufw allow OpenSSH
sudo ufw allow 8080/tcp
```

В облаке откройте `8080/tcp` и в группе безопасности / сетевых правилах
провайдера. Учтите, что Docker публикует порты в обход правил UFW:
`8080` доступен снаружи, даже если UFW его не разрешает, а `5432` защищён
привязкой к `127.0.0.1`.

## 5. База данных и миграции

```sh
docker compose up -d --wait db
docker compose run --rm migrate
docker compose run --rm migrate status
docker compose run --rm auth-migrate
docker compose run --rm auth-migrate status
```

`--wait` возвращает управление, когда `db` станет `healthy`. Сервис `migrate`
собирается из `ledger/Dockerfile` (этап `migrate`) и выполняет
`goose -dir /migrations postgres "$DATABASE_URL" up` внутри сети Compose,
поэтому порт PostgreSQL наружу не нужен; `auth-migrate` из `auth/Dockerfile`
делает то же для таблицы `users` с историей версий в `auth_goose_db_version`.
В `status` должны быть `Applied` три миграции Ledger и одна миграция Auth.

## 6. Запуск сервисов

```sh
docker compose up -d --build --wait ledger auth gateway
docker compose ps
docker compose logs ledger auth gateway
```

`ledger`, `auth` и `gateway` должны быть `(healthy)`, `migrate` и `auth-migrate` — `Exited (0)`.
В логах: `Ledger gRPC server listening on 0.0.0.0:50051`,
`Auth gRPC server listening on 0.0.0.0:50052`,
`Gateway connected to Ledger gRPC at LEDGER_ADDR=ledger:50051` и
`Gateway connected to Auth gRPC at AUTH_ADDR=auth:50052`.
Первая сборка образов на 2 vCPU занимает несколько минут.
Контейнеры работают с `restart: unless-stopped` и поднимаются после перезагрузки ВМ.

## 7. Проверка извне

С локального компьютера:

```sh
curl http://<VM_IP>:8080/ping
curl http://<VM_IP>:8080/ready
curl -X POST http://<VM_IP>:8080/api/auth/register \
  -H 'Content-Type: application/json' -d '{"username":"vm-user","password":"<надёжный_пароль>"}'
TOKEN=$(curl -s -X POST http://<VM_IP>:8080/api/auth/login \
  -H 'Content-Type: application/json' -d '{"username":"vm-user","password":"<надёжный_пароль>"}' \
  | sed -E 's/.*"access_token":"([^"]+)".*/\1/')
curl -X POST http://<VM_IP>:8080/api/budgets -H "Authorization: Bearer $TOKEN" \
  -H 'Content-Type: application/json' -d '{"category":"vm-еда","limit":500}'
curl -X POST http://<VM_IP>:8080/api/transactions -H "Authorization: Bearer $TOKEN" \
  -H 'Content-Type: application/json' -d '{"amount":450,"category":"vm-еда","date":"2026-11-06"}'
curl http://<VM_IP>:8080/api/transactions -H "Authorization: Bearer $TOKEN"
curl 'http://<VM_IP>:8080/api/reports/summary?from=2026-11-01&to=2026-11-30' -H "Authorization: Bearer $TOKEN"
```

Ожидаются `"pong"`, `{"status":"ready"}`, `201` с пользователем, `201` с бюджетом,
`201` с транзакцией и назначенным `id`, массив транзакций и `{"vm-еда":450}`
(для новой категории). Без заголовка `Authorization` прикладные эндпоинты отвечают `401`.
Регистрация открыта любому, кто знает адрес: при публичном доступе создайте
свои учётные записи и следите за таблицей `users`.
Если `/ping` не отвечает — проверьте правила провайдера для `8080/tcp`;
если `/ready` отвечает `503` — `docker compose logs ledger auth`.

## 8. Обновление и остановка

```sh
git pull
docker compose up -d --build --wait
docker compose logs -f --tail=100 gateway ledger auth db
docker compose down
```

`up --build` пересобирает изменённые образы, снова выполняет `migrate` и `auth-migrate`
(уже применённые миграции пропускаются) и перезапускает приложения с корректным
завершением активных запросов. `down` останавливает стенд, данные остаются
в томе `postgres_data`; `docker compose down -v` удаляет их безвозвратно.
