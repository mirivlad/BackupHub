# BackupHub в Docker

Официальный образ: `ghcr.io/mirivlad/backuphub`. Теги релиза: `0.8.0`, `v0.8.0` и `latest`.

## Быстрый запуск

```sh
docker volume create backuphub-state
docker run -d --name backuphub \
  --restart unless-stopped \
  -p 8443:8443 \
  -v backuphub-state:/var/lib/backuphub \
  ghcr.io/mirivlad/backuphub:0.8.0
```

При первом запуске создаётся самоподписанный сертификат в `/etc/backuphub` внутри контейнера. Откройте `https://IP-сервера:8443/` и создайте администратора:

```sh
docker run --rm -v backuphub-state:/var/lib/backuphub \
  ghcr.io/mirivlad/backuphub:0.8.0 bootstrap -data-dir /var/lib/backuphub
```

Для постоянного сертификата смонтируйте `server.crt`/`server.key` и задайте `BACKUPHUB_TLS_CERT`/`BACKUPHUB_TLS_KEY`. Альтернативно используйте `packaging/docker/compose.yaml` как пример Compose/Portainer.

## Обновление

Сохраните том состояния и ключи (`/var/lib/backuphub/master.key`, `restic.key`), затем замените тег образа и перезапустите контейнер с тем же томом. При переходе с 0.7.4 на 0.8.0 каталог SQLite v16 → v17 мигрирует автоматически, все снимки сохраняются, политика хранения по умолчанию остаётся выключенной. При переходе с 0.8.0 на сборку с автоматическим обслуживанием и единым журналом (схема v18) миграция v17 → v18 также выполняется автоматически: снимки и политики не меняются, а завершённые удаления без последующего успешного prune получают одну ожидающую задачу очистки на репозиторий.

```sh
docker pull ghcr.io/mirivlad/backuphub:0.8.0
docker rm -f backuphub
docker run -d --name backuphub --restart unless-stopped -p 8443:8443 \
  -v backuphub-state:/var/lib/backuphub ghcr.io/mirivlad/backuphub:0.8.0
```

## Возможности и ограничения образа

- Процесс работает от непривилегированного пользователя `backuphub` (UID/GID 1000); том состояния имеет права `0700`.
- В образе есть Restic, PostgreSQL client, SMB/SFTP утилиты и OpenSSL. Healthcheck проверяет `/api/v1/health`.
- Доступны основной репозиторий на томе `/var/lib/backuphub` (или путь из `BACKUPHUB_REPOSITORY`), локальные источники, смонтированные в контейнер только для чтения, а также классические SMB/SFTP/PostgreSQL источники.
- Привилегированные systemd socket-helper (`backuphub-storage` и `backuphub-remote`) в контейнере не запускаются. Разметка новых внешних хранилищ через веб-интерфейс и прямые read-only mount-режимы SMB/SFTP требуют DEB/systemd-установки или согласованной отдельной настройки helper на хосте. Для существующего репозитория можно смонтировать том и указать путь через `BACKUPHUB_REPOSITORY`.
- Для ротации и отдельного `prune` используется тот же веб-интерфейс и API; перед обновлением образа делайте копию тома состояния и ключей.
- Не публикуйте порт 8443 напрямую в Интернет без TLS-прокси и сетевых ограничений.

## Сборка локально

```sh
docker build -f packaging/docker/Dockerfile \
  --build-arg VERSION=0.8.0 \
  --build-arg BUILD_COMMIT="$(git rev-parse HEAD)" \
  --build-arg VITE_BUILD_COMMIT="$(git rev-parse HEAD)" \
  -t backuphub:local .
```
