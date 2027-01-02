# BackupHub в Docker

Официальный образ: `ghcr.io/mirivlad/backuphub`. Теги релиза: `0.9.2`, `v0.9.2` и `latest`.

## Быстрый запуск

```sh
docker volume create backuphub-state
docker run -d --name backuphub \
  --restart unless-stopped \
  -p 8443:8443 \
  -v backuphub-state:/var/lib/backuphub \
  ghcr.io/mirivlad/backuphub:0.9.2
```

При первом запуске создаётся самоподписанный сертификат в `/etc/backuphub` внутри контейнера. Откройте `https://IP-сервера:8443/` и создайте администратора:

```sh
docker run --rm -v backuphub-state:/var/lib/backuphub \
  ghcr.io/mirivlad/backuphub:0.9.2 bootstrap -data-dir /var/lib/backuphub
```

Для постоянного сертификата смонтируйте `server.crt`/`server.key` и задайте `BACKUPHUB_TLS_CERT`/`BACKUPHUB_TLS_KEY`. Альтернативно используйте `packaging/docker/compose.yaml` как пример Compose/Portainer.

## Обновление

Сохраните том состояния и ключи (`/var/lib/backuphub/master.key`, `restic.key`), затем замените тег образа и перезапустите контейнер с тем же томом. При переходе с 0.9.1 на 0.9.2 схема SQLite остаётся v18, данные, журнал, политики и расписания не мигрируют и не пересчитываются; исправлена только вёрстка журнала выполнения. При переходе с 0.9.0 на 0.9.1 уточнённая семантика правил хранения применяется при следующем предпросмотре и штатной ротации, схема также остаётся v18. При переходе с 0.8.0 на 0.9.0 каталог SQLite v17 → v18 мигрирует автоматически в одной транзакции: снимки, политики и история сохраняются, а завершённые удаления без последующего успешного prune получают одну ожидающую задачу очистки на репозиторий, которую служба автоматически выполняет после запуска. При переходе с 0.7.x сначала применяются прежние миграции (включая v17 с выключенной по умолчанию ротацией), затем v18. Текущая объединённая ветка добавляет миграции v18 → v19 (`file_snapshots.name_encoding` для длинных имён staging) и v19 → v20 (`schedule_runs.progress_json` для живого прогресса попытки); старые снимки, задания и история сохраняются и читаются без переписывания, а перед обновлением сохраните том состояния и ключи.

```sh
docker pull ghcr.io/mirivlad/backuphub:0.9.2
docker rm -f backuphub
docker run -d --name backuphub --restart unless-stopped -p 8443:8443 \
  -v backuphub-state:/var/lib/backuphub ghcr.io/mirivlad/backuphub:0.9.2
```

## Возможности и ограничения образа

- Процесс работает от непривилегированного пользователя `backuphub` (UID/GID 1000); том состояния имеет права `0700`.
- В образе есть Restic, PostgreSQL client, SMB/SFTP утилиты и OpenSSL. Healthcheck проверяет `/api/v1/health`.
- Доступны основной репозиторий на томе `/var/lib/backuphub` (или путь из `BACKUPHUB_REPOSITORY`), локальные источники, смонтированные в контейнер только для чтения, а также классические SMB/SFTP/PostgreSQL источники.
- Привилегированные systemd socket-helper (`backuphub-storage` и `backuphub-remote`) в контейнере не запускаются. Разметка новых внешних хранилищ через веб-интерфейс и прямые read-only mount-режимы SMB/SFTP требуют DEB/systemd-установки или согласованной отдельной настройки helper на хосте. Для существующего репозитория можно смонтировать том и указать путь через `BACKUPHUB_REPOSITORY`.
- Ротация, автоматический и ручной `prune`, ограниченные повторы обслуживания и единый журнал выполнения работают в контейнере так же, как в DEB-установке. Перед обновлением образа делайте копию тома состояния и ключей.
- Не публикуйте порт 8443 напрямую в Интернет без TLS-прокси и сетевых ограничений.

## Сборка локально

```sh
docker build -f packaging/docker/Dockerfile \
  --build-arg VERSION=0.9.2 \
  --build-arg BUILD_COMMIT="$(git rev-parse HEAD)" \
  --build-arg VITE_BUILD_COMMIT="$(git rev-parse HEAD)" \
  -t backuphub:local .
```
