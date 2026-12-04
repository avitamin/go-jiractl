# jiractl + local Jira mock: ручной runbook

Статус: инструкция для пользовательского smoke на Linux/WSL и Bash. Все Jira-данные синтетические, listener доступен только через loopback. Runbook не обращается к реальной Jira, не выполняет Jira mutations и не доказывает совместимость с целевым Jira Server/DC.

## 1. Запустить mock

Откройте два терминала в корне клонированного репозитория. В первом запустите mock с тестовым токеном из примера и оставьте сервер работать.

```bash
export MOCK_JIRA_PERSONAL_TOKEN='synthetic-mock-token'
make mock
```

Ожидается сборка `build/jiractl` и `build/jira-mock`, затем JSON с полями `url`, `directory`, `launcher`, `binary` и строка `Ready`. Сохраните напечатанный абсолютный путь `directory`, например `/tmp/jira-mock.XXXXXXXX`. Не закрывайте этот терминал до завершения live-проверок.

Если startup завершился с сообщением `MOCK_JIRA_PERSONAL_TOKEN environment variable is required`, экспортируйте переменную в этом же терминале и повторите `make mock`. Значение не записывайте в repository, команды или отчёт.

## 2. Подключить второй терминал

Во втором терминале экспортируйте то же synthetic-значение. Укажите только путь `directory` из свежего startup; не используйте каталог от уже остановленного сервера.

```bash
MOCK_REPO="$PWD"
export MOCK_JIRA_PERSONAL_TOKEN='synthetic-mock-token'
MOCK_DIR='/tmp/jira-mock.XXXXXXXX'
MOCK_CLI="$MOCK_DIR/jiractl"
test -x "$MOCK_CLI"
printf 'launcher check exit=%s\n' "$?"
```

Ожидается `launcher check exit=0`. Wrapper использует `$MOCK_DIR/config.toml`, его default profile `mock`, доверенный `$MOCK_DIR/ca.pem` и отдельный `$MOCK_DIR/state`. Передавать `--config` или `--profile` не нужно и нельзя. PAT берётся только из `MOCK_JIRA_PERSONAL_TOKEN` окружения второго терминала.

## 3. Проверить подключение и чтение

```bash
"$MOCK_CLI" doctor --probe
printf 'doctor probe exit=%s\n' "$?"

"$MOCK_CLI" issue get SYN-42 --fields summary,updated
printf 'issue get exit=%s\n' "$?"

"$MOCK_CLI" issue section SYN-42 comments --limit 1
printf 'comments exit=%s\n' "$?"

"$MOCK_CLI" issues search --jql 'project = SYN ORDER BY key ASC' --limit 3
printf 'search exit=%s\n' "$?"

"$MOCK_CLI" fields search --query summary
printf 'fields exit=%s\n' "$?"
```

Для каждой команды ожидаются exit 0, `status="ok"` и `meta.profile="mock"`. Дополнительно:

- `doctor --probe`: доступны identity, server info и search;
- `issue get`: `key="SYN-42"`, `summary="Synthetic issue 042"`;
- comments с `--limit 1`: `returned=1`, `total=137`, `next_cursor` непустой;
- search с `--limit 3`: возвращаются первые synthetic issues и непустой `next_cursor`;
- fields: найдено поле `summary`.

Непустой `next_cursor` означает наличие следующей страницы, а не потерю данных. Если команда вернула неожиданный exit или `status`, остановитесь и сохраните только exit, `error.code` и `status`; PAT в отчёт не включайте.

## 4. Создать snapshot

Создайте keys-файл без вывода PAT или Jira payloads:

```bash
printf '%s\n' 'SYN-42' > "$MOCK_DIR/keys.txt"
"$MOCK_CLI" snapshot create \
  --keys-file "$MOCK_DIR/keys.txt" \
  --fields summary,updated \
  --max-issues 1
printf 'snapshot create exit=%s\n' "$?"
```

Ожидается exit 0, `status="ok"`, `selected=1`, `captured=1`, `failed=0`, `selection_complete=true` и `capture_complete=true`. Скопируйте `data.snapshot_ref` из успешного ответа:

```bash
MOCK_SNAPSHOT='s_...'
"$MOCK_CLI" snapshot show "$MOCK_SNAPSHOT"
printf 'snapshot show exit=%s\n' "$?"
"$MOCK_CLI" snapshot read "$MOCK_SNAPSHOT" --issue SYN-42 --fields summary,updated
printf 'snapshot read exit=%s\n' "$?"
"$MOCK_CLI" snapshot diff "$MOCK_SNAPSHOT" "$MOCK_SNAPSHOT" --fields summary,updated
printf 'snapshot self-diff exit=%s\n' "$?"
```

Все три команды должны завершиться с exit 0. Self-diff полного snapshot должен иметь пустые `added`, `removed`, `changed` и `unknown`.

## 5. Проверить offline-чтение snapshot

После успешного шага 4 остановите mock в первом терминале через `Ctrl+C`. При штатной остановке сохраняется `$MOCK_DIR/journal.json`, а session directory намеренно остаётся под `/tmp`.

Wrapper требует PAT даже для local-команд, поэтому для проверки snapshot без credentials используйте собранный binary напрямую с теми же config и state:

```bash
env -i PATH=/usr/bin:/bin \
  HOME="$MOCK_DIR/home" \
  XDG_CONFIG_HOME="$MOCK_DIR/config" \
  XDG_STATE_HOME="$MOCK_DIR/state" \
  "$MOCK_REPO/build/jiractl" --config "$MOCK_DIR/config.toml" \
  snapshot show "$MOCK_SNAPSHOT"
printf 'offline snapshot show exit=%s\n' "$?"

env -i PATH=/usr/bin:/bin \
  HOME="$MOCK_DIR/home" \
  XDG_CONFIG_HOME="$MOCK_DIR/config" \
  XDG_STATE_HOME="$MOCK_DIR/state" \
  "$MOCK_REPO/build/jiractl" --config "$MOCK_DIR/config.toml" \
  snapshot read "$MOCK_SNAPSHOT" --issue SYN-42 --fields summary,updated
printf 'offline snapshot read exit=%s\n' "$?"
```

Ожидаются exit 0 без `MOCK_JIRA_PERSONAL_TOKEN` и без работающего mock server. Это подтверждает локальное чтение созданного snapshot; `env -i` само по себе не является доказательством сетевой изоляции.

## 6. Краткий отчёт

Не присылайте PAT, `url`, полные JSON payloads или содержимое state. Достаточно:

```text
startup: PASS|FAIL, exit ...
doctor / get / comments / search / fields: PASS|FAIL, exit ...
snapshot create / show / read / self-diff: PASS|FAIL, exit ...
offline show / read: PASS|FAIL, exit ...
journal created: YES|NO
unexpected: step ..., status ..., error.code ...
```

Каталог `/tmp/jira-mock.*` автоматически не удаляется. Если он больше не нужен, удаление выполняет пользователь самостоятельно.

Источники: [Jira mock design](JIRA-MOCK.md), [Jira mock acceptance matrix](JIRA-MOCK-ACCEPTANCE.md), [CLI contract](CLI-CONTRACT.md); команды сверены с `cmd/jira-mock/main.go`, `internal/cli` и `tests/e2e/basic_test.go`.
