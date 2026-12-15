# CLI contract: jiractl.v1

## Реализованный bootstrap

`jiractl version` и `jiractl --version` печатают `jiractl dev\n` (release version подменяется linker flag). Это текстовый служебный вывод, исключение из будущего JSON envelope. Ошибки bootstrap: stderr, exit 1; stdout ошибок пуст. Обе формы version проверяют конфигурацию перед выводом. `--help` показывает справку без загрузки конфигурации.

Persistent flags: `--config PATH`, `--profile NAME`. Отдельный Viper на экземпляр root; profile по умолчанию `default`. Файл выбирается только через `--config`, иначе `os.UserConfigDir()/jiractl/config.toml`; `JIRACTL_CONFIG` не выбирает файл. Отсутствующий default допустим, отсутствующий explicit или некорректный TOML — ошибка. Значения: flags → `JIRACTL_*` → TOML → defaults; nested key dots заменяются на underscores. Рабочий каталог и .env не используются. Для локальных команд PAT не требуется. Inline credential fields в TOML отклоняются до загрузки в основной Viper.

**Остальные разделы ниже — нормативный продуктовый контракт до приёмки v0.1.** Read-команды, JSON output, transport, artifacts и snapshot core реализованы в рабочем дереве; проверенные результаты и открытые gates перечислены в README и implementation plan. Присутствие команды не доказывает target compatibility или завершение всех release gates.

**Нормативная спецификация до приёмки выпуска.** `MUST` обозначает обязательное поведение, `SHOULD` — рекомендуемое с документированным исключением. Версия бинарника и версии схем независимы. Для Linux/WSL доступна отдельная сборка трёх операций v0.2. Доступность команды в запущенной сборке показывает `describe COMMAND_ID`. [Порядок настройки и проверки записи](jira-write-preview.md).

## 1. Общая форма и discovery

```text
jiractl [GLOBAL_OPTIONS] <resource> <operation> [ARGS] [OPTIONS]
```

Global options ставятся перед resource; command-specific options — после operation. Кодировки файлов и stdout — UTF-8. Default profile — `default`; для примеров настроен именно он. По умолчанию нет интерактивных вопросов, ANSI, прогресс-бара или попыток открыть браузер.

| Опция | Контракт |
|---|---|
| `--profile NAME` | Только имя существующего локального профиля; не URL |
| `--format json\|human` | По умолчанию `json`, независимо от TTY; human не является стабильным wire format |
| `--max-bytes N` | Весь stdout envelope, включая завершающий LF: default 8192; range 1024–32768 |
| `--deadline-seconds N` | Лимит времени всей команды, включая ввод подтверждения. По умолчанию 60 секунд, для `snapshot create` и `snapshot resume` 300 секунд. Допустимы значения от 1 до 1800 |
| `--debug` | Для продуктовых команд в stderr выводится одна строка с идентификатором команды, кодом результата, кодом выхода и длительностью `elapsed_ms` |

`--help` и `--version` — явные text-mode исключения. Все остальные data-команды в json mode, включая ошибки CLI parsing, MUST вернуть один JSON object + LF. Не логировать в stdout. Abrupt SIGKILL/сбой ОС не может гарантировать envelope; caller учитывает ненулевой exit и отсутствие/невалидность JSON.

T01: если команда ещё не распознана, envelope использует `command=cli.parse`, `data=null`, `meta.source=local`. При parsing/config-selection error `meta.profile` — валидное непустое выбранное имя, иначе literal `default` (без загрузки этого профиля). Невалидные format/max-bytes не отменяют JSON error: используется default budget. Ошибка классифицирует неизвестную команду, неизвестный флаг, неверные аргументы или глобальную опцию и даёт безопасную следующую команду в `error.recovery.hint`. Известные частые ошибки могут называться буквально; произвольные argv, JQL и сырой parser diagnostic не отражаются. Bootstrap version сохраняет существующий text/error contract.

```sh
jiractl describe issues.search
jiractl describe change.apply
jiractl doctor --probe
jiractl capabilities
```

`describe COMMAND_ID` показывает только одну команду: аргументы, значения по умолчанию, result schema ID, exit codes и короткий пример. `--section summary|input|output|errors` ограничивает раздел; default summary. Большой schema result также идёт через artifact. Не печатать весь каталог инструментов в каждом ответе.

## 2. Configuration и PAT

Пользовательский config — вне репозитория, через platform-appropriate config directory. Проект не может незаметно изменить trusted base URL, secret source, CA или write policy. Не подхватывать произвольный `.env` из клонированного репозитория.

Пример `examples/profile.toml`:

```toml
[profiles.default]
base_url = "https://jira.example.internal/jira"
deployment = "server_dc"
pat_env = "JIRA_PERSONAL_TOKEN"
# ca_bundle = "/trusted/path/company-ca.pem"
read_concurrency = 4
metadata_ttl_seconds = 900
artifact_retention_days = 7
artifact_quota_bytes = 1073741824
```

Значение PAT читается из указанного environment variable; значения токена в TOML/argv не допускаются. Секретный file/keychain provider можно добавить позднее без изменения contract. PAT передаётся только `Authorization: Bearer …` [S8].

В профиле чтения относительный `ca_bundle` отсчитывается от каталога загруженного файла конфигурации. При настройке только через окружение нужен абсолютный путь. В системной политике записи `ca_bundle` всегда задаётся абсолютным путём. Клиент и политика удаляют завершающий `/` из `base_url`, сохраняя путь экземпляра Jira.

MUST сохранить context path при сборке URL. MUST отказать URL с userinfo, неподдержанным scheme, query/fragment. HTTPS обязателен в production profile. Custom CA — вместо `verify=false`. По умолчанию redirects не следовать; same-origin redirect может быть отдельно разрешён trusted config после проверки context path. Никогда не переносить PAT на другой origin.

`doctor --probe` выполняет только согласованные read probes: server info, current identity, минимальный доступ к search. Возвращает deployment/version/build/principal availability и ограничения, а не все пользовательские данные. 200 HTML от SSO proxy — protocol/authentication diagnostic, не успешный JSON-ответ. `/serverInfo` и `/myself` недоступны — отдельные состояния, а не догадка о версии.

T01: без подтверждённого principal разрешены диагностика и inline reads, но создание Jira-derived artifacts/cursors/runs/snapshots возвращает `PRECONDITION_FAILED` (exit 7). Principal подтверждается по непустому Jira user `key` как `key:<raw key>`; при отсутствии key — по непустому `name` как `name:<raw name>`. Offline reads проверяют recorded namespace и выбранный profile/base URL без сети и без PAT. Cursor/resume дополнительно требуют текущего совпадающего principal. Значение PAT не участвует в namespace. Jira namespace имеет `kind=jira`, canonical base_url, profile, principal, schema_version; purely-local artifacts (`describe`) используют `kind=local`, profile, schema_version, без base_url/principal. Эти namespaces не взаимозаменяемы.

## 3. Общий envelope

```json
{
  "schema_version": "jiractl.v1",
  "command": "issue.get",
  "status": "ok",
  "data": {
    "id": "10421",
    "key": "APP-421",
    "summary": "Сохранение формы",
    "status": {"id": "3", "name": "In Progress"},
    "assignee": {"name": "developer", "key": "u123"},
    "updated": "2026-09-04T15:30:00Z"
  },
  "meta": {
    "source": "jira",
    "profile": "default",
    "complete": true,
    "delivery": "inline",
    "observed_at": "2026-09-05T00:00:00Z"
  }
}
```

`status` — `ok|partial|error`. `command` — стабильный dotted ID, не полная command line. `meta.source` — `jira|artifact|snapshot|local`; `observed_at` для live означает время наблюдения, не время последнего изменения issue. В snapshot отдельно хранится исходное `fetched_at`; offline read не делает данные свежими.

Нормативная базовая схема — `contracts/response.schema.json`. Command data models документированы ниже; стартовые схемы — `issue`, `snapshot-manifest`, `change-plan`. Новые необязательные поля могут добавляться в `jiractl.v1`; удаление/переименование/изменение смысла/типа требует новой major schema. Consumers MUST игнорировать неизвестные optional response properties, но MUST отвергать неизвестный major schema. Входы строго валидируются: неизвестные flags/properties — ошибка, не игнорирование.

### 3.1 Что означает complete

`meta.complete=true` означает полноту **запрошенной единицы**: одного issue projection, одной страницы collection или заданного capture scope. Это не «вся Jira», не отсутствие скрытых permission-filtered issues и не автоматически весь JQL result set. Для collection обязательно отдельное pagination. Для snapshot обязательно selection/capture completeness.

Поле, которое не запрашивали, не добавляется. Поле, которое Jira вернула как null, сохраняется как null. Requested field, отсутствующее в ответе, сопровождается `meta.field_states[field]="unknown"` или конкретным доказанным состоянием. Нельзя объявлять `not_authorized` без такого свидетельства. Нельзя подменять неизвестное значение пустой строкой/массивом.

### 3.2 Переполнение вывода

Если полный command result не помещается в budget, MUST сначала атомарно записать **весь выбранный нормализованный результат** в artifact и вернуть:

```json
{
  "schema_version": "jiractl.v1",
  "command": "issues.search",
  "status": "ok",
  "data": null,
  "artifact": {"ref": "a_0123456789abcdef0123456789abcdef", "kind": "json", "bytes": 47210},
  "meta": {
    "source": "jira", "profile": "default", "complete": true,
    "delivery": "artifact", "item_count": 25,
    "hint": "jiractl --max-bytes 8192 artifact read a_0123456789abcdef0123456789abcdef --pointer /items --offset 0 --limit 10",
    "pagination": {"returned": 25, "total": 100, "next_cursor": "c_0123456789abcdef0123456789abcdef"}
  }
}
```

Spill — **не data truncation**, поэтому status остаётся ok, если source complete. Вывод не содержит часть JSON или незаметно потерянные строки. Нет автоматически урезанного description под видом полного. Artifact содержит выбранные поля, а не все существующие поля Jira; исходные тексты этих полей сохраняются без semantic summarization.

T01: spill blob содержит JSON значения `data`, без внешнего envelope. `bytes` и `sha256` вычисляются по точным UTF-8 bytes blob. Namespace, provenance и исходные completeness metadata хранятся отдельно; targeted read сохраняет их смысл.

Если source endpoint возвращает неполную запрошенную секцию, это partial/complete=false независимо от размещения. Если artifact нельзя безопасно сохранить, вернуть storage error; не выбрасывать данные в stdout вне budget. Envelope ошибки всегда небольшой. До записи в Jira проверить способность создать local journal/receipt; операция не должна зависеть от последующего вывода огромного payload.

## 4. Read-команды v0.1

| Command ID / CLI | Вход | Data |
|---|---|---|
| `describe` / `jiractl describe ID` | ID, optional section | Описание одной команды |
| `doctor` / `jiractl doctor --probe` | probe=false по умолчанию; без probe только local config validation | Диагностика и version/capability evidence |
| `capabilities` / `jiractl capabilities [--refresh]` | optional refresh; только ограниченные read probes | operation → state/evidence/checked_at |
| `issues.search` / `jiractl issues search` | `--jql-file PATH` или `--jql TEXT`, взаимоисключающие; либо только `--cursor REF` | `{items:[Issue], page:{returned,total,next_cursor}}` |
| `issue.get` / `jiractl issue get KEY_OR_ID` | `--preset brief|analysis` или `--fields CSV` | Issue |
| `issue.section` / `jiractl issue section KEY_OR_ID SECTION` | section: description, comments, links, attachments; limit/cursor для коллекций | `SectionResult` |
| `fields.search` / `jiractl fields search --query TEXT` | optional query, `--limit 25`, cursor | Field metadata collection |
| `snapshot.create` / `jiractl snapshot create` | query file или issue-keys file, max-issues, preset/fields | SnapshotManifest |
| `snapshot.resume` / `jiractl snapshot resume RUN_REF` | ранее созданный run | Новый final snapshot manifest после продолжения |
| `snapshot.show` / `jiractl snapshot show SNAPSHOT_REF` | immutable ID | SnapshotManifest |
| `snapshot.read` / `jiractl snapshot read SNAPSHOT_REF` | `--issue KEY_OR_ID`, optional `--section SECTION` или `--fields CSV` | Issue или SectionResult из snapshot |
| `snapshot.diff` / `jiractl snapshot diff BEFORE AFTER` | `--fields CSV`, default summary,status,assignee,updated | Added/removed/changed/unknown records |
| `artifact.read` / `jiractl artifact read REF` | pointer и диапазон | Selected value/chunk + continuation |
| `artifact.export` / `jiractl artifact export REF --out PATH` | новый output path | Receipt с path/bytes/hash; payload только в файле |
| `artifact.prune` / `jiractl artifact prune` | default preview; `--apply` для удаления expired/unpinned local blobs | Counts/bytes; Jira не меняется |

Root global flags разрешены для всех. Неописанная команда — validation error. Команды v0.2 до их реализации MUST отсутствовать в capability `supported`; `describe` может показывать `availability=planned`, но Skill MVP их не рекламирует как рабочие.

### 4.1 Issues и поля

Issue ID хранится строкой. Issue key не преобразуется в URL и не интерпретируется shell. Identifier MUST быть одним безопасным path segment; запретить slash/backslash, control characters, traversal и encoded separators. Не навязывать всем DC project keys Cloud regex. Допустимые бизнес-форматы keys определяются profile/target, URL safety — отдельно.

`brief`: id, key, summary, status{id,name}, assignee{name,key}|null, updated. `analysis`: brief + description{format,text}|null, issue_type, priority, labels, components, fix_versions, links. Source field IDs отображаются явно в normalized fields. `--fields` и явно указанный `--preset` взаимоисключающие. Identity id/key всегда сохраняется. Custom fields доступны как `custom_fields.customfield_N` с оригинальными JSON values и schema metadata при необходимости.

`description.format` — `jira-wiki|plain|unknown`; не отправлять DC-текст в ADF-конвертер по умолчанию. Не удалять разметку/таблицы в lossless record. HTML renderedFields не включать автоматически.

`SectionResult` содержит `issue_id`, `issue_key`, `section`, `value` (для description) либо `items` (для коллекции), и section completeness/page metadata. Comments читаются отдельным paginated endpoint, а не считаются полными по встроенному полю issue. Attachments v0.1 — только metadata, не bytes/base64. Links — нормализованные входящие/исходящие связи с IDs и направлением.

### 4.2 Pagination

`issues search --limit N`: default 25, range 1–100; это максимум записей **одного invocation**, не общий лимит всего JQL. Server-side maxResults может быть меньше. Default fields — brief. `total` — integer или null, а не придуманное число. `next_cursor=null` только когда конец достоверно известен; неопределённый конец выражается предупреждением/partial.

Cursor — opaque локальный ref на query/fields/order/profile/principal/next offset. Он не содержит PAT и не принимается как URL. `issues search --cursor C` не допускает новых JQL/fields/limit; изменённый запрос начинает новый traversal. Expired/corrupt/cross-profile cursor — typed error.

При spill artifact содержит **всю уже полученную страницу**, а cursor переходит к следующей серверной странице. Для анализа всех данных caller сначала читает текущий artifact, затем следует next_cursor. Не использовать CLI output budget как server page size.

`fields.search`, comments и остальные collections имеют собственные cursors с теми же принципами. Разные API endpoint pagination не притворяются одинаковыми HTTP-протоколами: adapter переводит их в общий CLI контракт.

Live pagination — best effort. Concurrent edits могут изменять membership/order. Дедупликация наблюдавшихся IDs не доказывает отсутствие пропусков. Caller может передать JQL с устойчивым ORDER BY; CLI не переписывает произвольный JQL наивной строковой конкатенацией.

## 5. Snapshots и массовый сценарий

```sh
jiractl snapshot create --jql-file queries/backlog.jql --max-issues 100 --preset analysis
jiractl snapshot show s_0123456789abcdef0123456789abcdef
jiractl snapshot read s_0123456789abcdef0123456789abcdef --issue APP-421 --section description
jiractl snapshot diff s_0123456789abcdef0123456789abcdef s_abcdef0123456789abcdef0123456789ab --fields status,assignee
```

`--jql-file PATH` и `--keys-file PATH` взаимоисключающие. Keys file — UTF-8, один key/ID на строку; blank lines игнорируются, comments не интерпретируются. `--max-issues` обязателен для JQL, range 1–10000; для keys file default — число уникальных inputs, максимум 10000. `--sections comments,links,attachments` явно добавляет коллекции; description принадлежит analysis preset. Для comments `--max-comments-per-issue` default 1000, range 1–10000: достижение cap при наличии ещё данных делает capture partial. Полная история changelog не входит в v0.1.

Алгоритм MUST быть обычным кодом: persist run → enumerate IDs с de-dup → freeze membership → hydrate units → persist/checkpoint → finalize immutable manifest. Уже полученные достаточные fields SHOULD переиспользоваться вместо дублирующего get issue. Запросы limited-concurrency; LLM не вызывается. Cancellation оставляет проверяемый run для resume.

`run_ref=r_…` указывает на изменяемую запись прогресса, `snapshot_ref=s_…` — на неизменяемый снимок. `resume` использует сохранённый состав задач, загружает оставшиеся данные и создаёт новый снимок. Ранее опубликованный частичный снимок остаётся доступен. Хранилище проверяет ревизию при каждом сохранении прогресса и при публикации снимка. Если другой процесс успел обновить ту же ревизию, устаревшая команда возвращает `PRECONDITION_FAILED` и `run_ref`. Сбой между ответом Jira и сохранением страницы допускает повторное чтение этой страницы.

После завершения hydration выбранного membership run получает обычный retention, в том числе при `limited_by=source`: такой результат остаётся partial, но завершённые units уже не требуют recovery. Повторная оценка неизвестного исходного membership требует нового capture; resume не меняет зафиксированный membership. Snapshot manifests также имеют retention; только незавершённые runs удерживают зависимости вне срока.

Manifest MUST включать:

- instance/profile/principal namespace; schema/CLI version; query hash и reference на query input; selected immutable issue IDs;
- started_at/finished_at; first/last observation; consistency=`best_effort`;
- requested fields/sections; selected/captured/failed counts; field/section completeness;
- `selection_complete`: исчерпан ли весь источник; `limited_by`: `user|source|none`; `capture_complete`: все ли данные выбранного scope получены;
- per-issue fetched_at/source.updated/hash, unavailable records и типизированные errors;
- refs/checksums payloads и resume run_ref для незавершённой работы.

T01: manifest содержит `cli_version`, nullable `first_observed_at`/`last_observed_at`, `records_sha256` и `scope.membership_sha256`. `records_ref` указывает на массив записей по `contracts/snapshot-record.schema.json`: field states, section completeness и descriptors страниц, fetched_at/source_updated, payload descriptor или null, типизированные errors. Null observation означает отсутствие успешного наблюдения. Синтетические нулевые checksums в examples — placeholders; исполняемые captures вычисляют реальные hashes. Semantic tests проверяют ссылки, hashes, counts и соответствие complete состояниям записей.

При 500 совпадениях и `--max-issues 100` успешный снимок содержит `selected=100`, `selection_complete=false`, `limited_by=user` и `capture_complete=true`. Та же граница действует для `--keys-file`. Ключ и ID одной задачи дают одну запись. Если Jira возвращает `NOT_FOUND_OR_NOT_VISIBLE`, команда сохраняет ошибку с исходным ключом и продолжает со следующего. Такой снимок имеет статус `partial` и код выхода 9. `capture_complete` отражает полноту данных по задачам, для которых известен ID. Ошибка загрузки обязательной секции делает `capture_complete=false`.

Snapshot НЕ атомарный point-in-time dump Jira. Временные окна и source versions сохраняются честно. Diff между разными instances/principals/проекциями MUST отклоняться, если сопоставимость не подтверждена. Отсутствующее в одном partial snapshot issue отмечать `unknown`, а не `deleted`. Для сравнения брать пересечение запрошенных полей или явно ошибаться; не объявлять незапрошенное поле удалённым.

## 6. Artifact store

Refs имеют вид `a_`/`c_`/`s_`/`r_`/`p_` + 32 lowercase hex; являются непрозрачными handles, не security tokens. Default output не содержит absolute state paths. Store — user-private, не shared global `/tmp` и не Git repo. Default retention 7 дней, quota 1 GiB. Active run/plan dependencies защищены от prune; удаление зависимых data требует явной политики.

Каждый blob записывается atomic temp+rename, с checksum и правами пользователя. SQLite manifests и blob publication согласуются recovery-процедурой; orphan cleanup не удаляет referenced blobs. Проверять symlinks/path traversal, collisions, permissions и concurrent writers. POSIX 0700/0600; Windows — эквивалентные ACL после отдельной проверки.

Реализованный read-only slice открывает store только при необходимости: inline Jira reads не создают и не меняют state directory. Store нужен для spill, сохранения/чтения cursor, snapshots и локальных artifacts. PAT читается из настроенной environment variable и в store не сохраняется. Отсутствие PAT возвращает `AUTHENTICATION_FAILED`, exit 3, без попытки сохранить credentials.

State root выбирается из абсолютного `XDG_STATE_HOME`, иначе `$HOME/.local/state`, с подкаталогом `jiractl`. Существующие каталоги и manifest проверяются на 0700/0600 без безусловного `chmod`; небезопасные permissions отклоняются, автоматически не исправляются. Если нужная filesystem-операция недоступна, возвращается `STORAGE_ERROR`, exit 11: `error.details.operation` и `reason` объясняют отказ без исходных путей и сырых системных сообщений. Открытие существующего store само по себе не гарантирует доступности последующей записи. Silent fallback отсутствует. Для ошибки открытия `error.recovery.hint` предлагает явный выбор нового private state directory:

```sh
state_dir="$(mktemp -d /tmp/jiractl-state.XXXXXX)" && export XDG_STATE_HOME="$state_dir"
# Затем повторить исходную read-команду в том же окружении.
```

Это не переносит ранее выданные refs: они остаются в исходном store. Для их чтения нужно восстановить безопасный доступ к исходному каталогу. Временный каталог автоматически не удаляется.

```sh
jiractl artifact read a_0123456789abcdef0123456789abcdef --pointer /items --offset 0 --limit 10
jiractl artifact read a_0123456789abcdef0123456789abcdef --pointer /items/0/description/text --char-offset 0 --char-limit 2000
jiractl artifact export a_0123456789abcdef0123456789abcdef --out ./export/issues.json
```

Pointer — RFC 6901 JSON Pointer, не исполняемое выражение. Для array: offset/limit; для string: char-offset/char-limit по Unicode code points. Нельзя смешивать. `artifact.read` возвращает максимально помещающийся префикс массива; `meta.pagination.returned` равен фактической длине `data`, `total` равен длине выбранного массива, а исходная серверная страница остаётся в `meta.source_pagination`. Продолжение содержит точный offset и готовую команду в `meta.hint`. Если один element или объект не помещается, вернуть `OUTPUT_BUDGET_EXCEEDED`, `data=null` и команду чтения существующего строкового pointer в `error.recovery.hint`. String chunk уменьшается до безопасного budget и сообщает `next_char_offset`; JSON остаётся валидным.

`artifact.export` не перезаписывает существующий файл; `--overwrite` требует отдельного явного флага. Запрещены symlink destinations и выход за разрешённые caller paths. Export receipt может показывать явно заданный пользователем path. Automatic log upload/telemetry отсутствует. Cache revoke не удаляет уже экспортированные копии: этот предел указан в документации.

## 7. Контролируемая запись v0.2

Первый срез охватывает `comment.add`, `issue.update` для `summary` и `description` и `issue.transition`. Одна операция создаёт один план и допускает одну попытку записи. Команды этого раздела относятся к v0.2.

```sh
jiractl change plan --operation issue.update --input changes/update.json
jiractl change show p_0123456789abcdef0123456789abcdef
jiractl change approve p_0123456789abcdef0123456789abcdef
jiractl change apply p_0123456789abcdef0123456789abcdef
jiractl change reconcile p_0123456789abcdef0123456789abcdef
```

`change plan` получает метаданные чтением, сохраняет неизменяемый план и возвращает цель, ожидаемое состояние, риск, срок и digest. Вход — JSON из файла или stdin (`--input -`), до 1 MiB. Неизвестные операции, поля и неоднозначные идентификаторы отклоняются. Все значения для отправки фиксируются в плане.

| Операция | Вход и контроль при просмотре |
|---|---|
| `comment.add` | Задача, полный текст и формат, видимость (обычная видимость задачи либо проверенное ограничение по группе/роли). Владелец видит также видимость по умолчанию. Рекомендуемый уровень — низкий. |
| `issue.update` | Например, `{"issue":"APP-421","fields":{"description":"Новый текст"}}`. Передать хотя бы одно поле. Заголовок — непустая строка. Явный `null` очищает поле, если это разрешает edit metadata. Владелец видит удаляемый и добавляемый текст. Уровень — минимум `medium`, включая прежнее значение. |
| `issue.transition` | Задача, точный transition ID, обязательные значения с доступного transition screen и сведения, требуемые ребром. Владелец видит исходный статус, действие, целевой статус, поля и основания. Рекомендуемый уровень — средний. |

Входы описаны в [comment-input](../contracts/comment-input.schema.json), [update-input](../contracts/update-input.schema.json) и [transition-input](../contracts/transition-input.schema.json). Для ребра передачи объект `handoff` обязателен. В нём указываются вложенный `comment` с полями `body`, `format`, необязательной `visibility`, а также `environment`, `version` и `deployment_url`. Передача относится к указанной задаче. `fields` разрешает только обязательные поля выбранного перехода и значения, подтверждённые его метаданными. Если корректную видимость комментария или обязательное поле определить невозможно, планирование останавливается.

### 7.1 Политика и личное разрешение

Linux/WSL читает действующую политику только из `/etc/jiractl/write-policy.toml`. Файл и каталог принадлежат root, недоступны для записи другим пользователям, подмена symlink запрещена. Владелец проверяет diff предложенного TOML и сохраняет его через `sudoedit`. Политика связывает точный экземпляр Jira (HTTPS с context path), проекты, разрешённые операции, уровни подтверждения и доверенный открытый ключ. Для записи доверенные настройки TLS и идентичность целевого экземпляра нельзя переопределить рабочим профилем, `--config` или окружением. Отсутствие политики, разрешения или применимого правила закрывает запись. Чтение остаётся доступным.

Ребро политики указывает исходный статус, конкретный переход, целевой статус и необходимые условия. Идентификаторы берутся из Jira metadata. Перед каждым переходом агент читает `metadata transitions KEY` от текущей учётной записи и сверяет исходный статус, доступное действие и целевой статус с намерением владельца. Нельзя выводить маршрут из типа задачи, её прежнего статуса или переходов другой задачи. Если требуемого перехода в работу, на ревью, в QA или к закрытию нет, агент сообщает доступные действия и останавливается. Закрытие допустимо после фактического завершения работы и только через доступный переход. Для передачи на проверку агент включает в текст комментария отдельные строки `Стенд: …`, `Версия: …` и `Выкладка: https://…`. Ссылка должна быть без учётных данных. Агент сверяет артефакт, успешную выкладку и стенд в системе развёртывания. CLI проверяет правила конкретного ребра и `comment.add` этого проекта. В `rules` фиксируются условия каждого правила. Изменение любого применимого условия требует нового плана, даже если итоговый риск остался прежним. Максимальный уровень двух правил определяет риск передачи. Любая запись `summary` или `description` поднимает минимум до `medium`. В digest входят прежние и новые значения, полный комментарий и его видимость.

В режиме `inline` (по умолчанию) переход и комментарий отправляются одним POST через `update.comment[0].add`. Когда экран перечисляет поле комментария, требуется операция `add`. Если метаданные перехода не перечисляют поле комментария, `change show` возвращает `comment_warning`, а `change approve` показывает предупреждение до подписи. Совместимость устанавливает серверная приёмка конкретного ребра.

Для перехода со встроенным комментарием `status_matches` отражает только совпадение статуса. Общий результат `matches=true` требует совпадения статуса, исполнителя при его проверке и `comment_observation=first_observed`. При отсутствии комментария, неоднозначности или неполном поиске комментария результат равен `false`, если удалось сравнить состояние задачи. При недоступном статусе или обязательном исполнителе общего результата нет. Код выхода 0 при полном чтении допускает `matches=false`. Ответ 204 и `state=applied` подтверждают получение успешного HTTP-ответа. Они не доказывают публикацию комментария или его авторство.

Если правило перехода содержит `take_work = true`, оно также содержит непустой `issue_type_ids`. При подготовке CLI читает type, status и assignee задачи. Задача текущего principal может перейти в «В работе» без изменения assignee. При явном `assignee: null` CLI добавляет current principal только когда transition metadata содержит `assignee` с операцией `set`. Другой, отсутствующий или изменившийся assignee даёт `PRECONDITION_FAILED` (exit 7) до отправки. Сформированное назначение, type и исходный assignee входят в expected state и digest; `reconcile` для такого плана возвращает наблюдаемые status и assignee. Это клиентская проверка с `concurrency_guarantee=best_effort`.

Если после создания MR доступно ребро на ревью и оно разрешено политикой, агент берёт из GitLab `web_url` этого MR и готовит соответствующий план. Для ребра, требующего MR, в политике задаются `require_merge_request_url = true` и риск `low` либо `medium`. Поле входа `merge_request_url` обязательно и допустимо только для ребра с этим условием. Несовпадение входа с действующим условием даёт `PRECONDITION_FAILED` (exit 7) до отправки. Low-переход на ревью проходит `plan → apply → reconcile`; medium сохраняет подпись владельца.

Владелец видит прямую HTTPS-ссылку на MR без учётных данных, параметров запроса и фрагмента. Ссылка входит в digest плана вместе с задачей и переходом. Наличие MR подтверждает агент. CLI обращается только к Jira и передаёт ей ID перехода и требуемые Jira-поля. Ребро передачи после выкладки определяется отдельным условием `handoff`.

`change approve` выполняет только локальное действие. Владелец видит цель и полное изменение из сохранённого плана в своём терминале. Для v2 low действует порядок `plan → apply → reconcile` без TTY. Явный `approve` возвращает `approval_required=false`, состояние остаётся `planned`. Для medium владелец видит полные старые и новые значения и один раз подписывает весь план зашифрованным ключом Ed25519 через свой терминал. Сохранённые v1 используют прежний digest, low-токен после ручного yes или подпись medium. Старый handoff проверяет ранее опубликованный комментарий по квитанции. Для v1 с защищённым полем обязательны подпись medium и прежнее значение в плане.

#### Передача QA в два запроса

Правило `handoff_mode = "comment_first"` требует `issue.transition`, `handoff = true`, `risk = "medium"` и разрешение `comment.add` того же проекта. Вход остаётся прежним. Для `jiractl.plan.v3` подпись охватывает правила, порядок `steps = ["comment.add","issue.transition"]`, исполнителя, статусы и полный текст с видимостью. Владелец подписывает план один раз. Исполнитель должен совпадать с текущим пользователем. Обязательное поле comment на самом переходе несовместимо с этим режимом.

Перед первой записью требуется полный снимок ID. SQLite резервирует место под обе квитанции и фиксирует захват шага. После POST комментария CLI сохраняет ID из ответа 201, затем проверяет комментарий по ID на этой задаче, автора, текст (CRLF и LF равнозначны) и видимость. Перед вторым POST повторно проверяются подпись, срок, профиль, политика, задача и переход. POST перехода не включает `update.comment`. Вторая квитанция подтверждает 204. Агент запускает `change reconcile` отдельно. Исполнителя проверяем перед обеими записями. После перехода Jira может назначить тестировщика. В v3 для `matches=true` требуется состояние applied, совпадение статуса и единственный новый совпадающий комментарий с ID из квитанции при полных выборках. Значение `comment_verified` в apply относится к проверке перед переходом, в reconcile — к текущему чтению.

После сохранения ID до захвата перехода можно продолжить `change apply PLAN_REF` с действующей подписью. После истечения срока `change plan --resume PLAN_REF` исключает `--operation` и `--input`, проверяет опубликованный комментарий и исходную задачу, атомарно заменяет право продолжения старого плана новым. В digest входят `resume.plan_ref`, `resume.comment_id` и `steps = ["issue.transition"]`. Нужна новая подпись. После возможной отправки без квитанции разрешена только сверка. Совпадение текста не даёт права продолжить без сохранённого ID. CLI никогда не удаляет опубликованный комментарий при сбое перехода.

### 7.2 Идентичность плана, отправка и неопределённый результат

`contracts/change-plan.schema.json` задаёт payload с операцией, уровнем риска, project ID, точным base URL, профилем, principal, входом, ожидаемым состоянием и сроком. Срок задаёт положительное целое `plan_ttl_seconds` в системной политике, по умолчанию 900 секунд. Увеличение срока в политике сохраняет исходное время истечения существующего плана. Уменьшение требует нового плана, если прежний интервал превышает текущий лимит. Digest — SHA-256 от canonical UTF-8 JSON payload (ключи объектов отсортированы, разделители `,` и `:`, ensure_ascii=false, без завершающего LF, NaN/Infinity запрещены, порядок массивов и исходный Unicode сохраняются). В digest не входят сам digest, подпись и квитанция. Согласие связано с plan ref и digest, тем самым с целью, содержимым, principal и сроком. Замена плана требует нового подтверждения.

До записи `apply` сверяет plan ref, digest, срок, текущую политику и разрешение нужного уровня. Для среднего риска проверяет подпись по действующему доверенному ключу. Сверяет экземпляр, principal и ожидаемое состояние по свежим данным. При доступной и проверенной атомарной серверной защите использует её. В остальных случаях квитанция содержит `concurrency_guarantee=best_effort`: между последним чтением и записью остаётся окно гонки.

В SQLite атомарно резервируется отправка каждого шага плана. Из `planned` доверенный v2 low сразу переходит в `applying`. Для остальных требуется `approved`. Терминальные исходы — `applied`, `failed` и `outcome_unknown`. До отправки `applying` сохраняется устойчиво. Для `applied` повторный вызов возвращает прежнюю квитанцию. После сбоя при возможной отправке результат неизвестен (exit 10), автоматической повторной отправки нет. `change reconcile` выполняет только ограниченные проверки чтением и возвращает наблюдения. Совпадение состояния само по себе не доказывает авторство или отсутствие дублей.

Лимит журнала равен `artifact_quota_bytes` профиля и учитывается отдельно от файлов артефактов. До захвата составного плана читаются видимые ID комментариев. В одной транзакции SQLite сохраняет снимок победителя с признаком полноты и выделяет 16 KiB под квитанцию. После 204 CLI сохраняет результат до следующего GET. Отдельный reconcile вычитает исходные ID и проверяет автора, точный текст и видимость. Автор сопоставляется по атрибуту сохранённого principal (`key` или `name`). Только один кандидат при двух полных просмотрах получает `first_observed_comment_id`. Если у другого нового комментария с тем же текстом и видимостью отсутствует нужный атрибут автора, идентификация остаётся неполной. Бюджет одного просмотра — до 20 страниц по 50 записей и 15 секунд. При неполной сверке CLI возвращает доступные наблюдения и сохранённую квитанцию при её наличии с `status=partial`, `meta.complete=false` и кодом выхода 9. Если прочитать статус задачи не удалось, поле `matches` отсутствует. Для issue.update каждое отправленное поле получает match, mismatch или absent. При исчерпании квоты CLI возвращает `STORAGE_ERROR` до обращения на запись. Записи журнала сохраняются для повторного получения квитанций, передачи задач и разбора неопределённых результатов.

Read retries: allowlist семантически безопасных read operations, включая POST search; max 3 attempts, exponential backoff с jitter, sane clamp Retry-After, общий deadline. 401/403/validation не retry. Write retries автоматом отсутствуют в v0.2, даже если ошибка выглядит временной, кроме доказанной до отправки ошибки локальной валидации, при которой запроса вообще не было.

## 8. Ошибки и exit codes

Error object: `{code,message,retryable,details?,recovery?}`. `message` не содержит секретов и полного upstream body. `recovery` — typed hint/описание, не исполняемый shell из ответа сервера. Retriable означает допустимость retry по контракту, не обязанность бесконечно повторять.

| Exit | Категория / примеры |
|---|---|
| 0 | Успех; help/version; empty successful search |
| 2 | Usage/schema/JQL validation, AMBIGUOUS_IDENTIFIER |
| 3 | AUTHENTICATION_FAILED |
| 4 | FORBIDDEN, если Jira явно вернула отказ |
| 5 | NOT_FOUND_OR_NOT_VISIBLE; не утверждать существование/отсутствие скрытого issue |
| 6 | UNSUPPORTED_CAPABILITY / отсутствующий подтверждённый endpoint |
| 7 | PRECONDITION_FAILED / PLAN_EXPIRED / OUTPUT_BUDGET_EXCEEDED. Истечение срока в `change approve` и конфликт ревизий в `snapshot resume` возвращают PRECONDITION_FAILED |
| 8 | TRANSPORT_FAILED / DEADLINE_EXCEEDED, в том числе по истечении времени на интерактивное подтверждение |
| 9 | PARTIAL_RESULT: часть запрошенного scope не получена |
| 10 | WRITE_OUTCOME_UNKNOWN; auto retry запрещён |
| 11 | INVALID_REFERENCE / STORAGE_ERROR / quota/checksum/cursor mismatch |
| 12 | POLICY_DENIED: запись disabled, approval mismatch, unsafe target |
| 70 | INTERNAL_ERROR, санитизированный trace ID |
| 130 | Обработанный interrupt; checkpoint сохранён по возможности |

Если retryable read исчерпал лимит, retryable может быть true с backoff hint. Для outcome_unknown всегда false. Не преобразовывать любую upstream exception в пустой successful list.

## 9. Обязательные invariants для тестов

Детальный нормативный план synthetic Jira wire/self-test/subprocess cases и их disposition находится в [Jira mock acceptance matrix](JIRA-MOCK-ACCEPTANCE.md); он не меняет команды, schema, exit codes или retry policy этого контракта.

JSON stdout валиден и не превышает budget; Unicode и oversized single fields не ломают chunking. Spill сохраняет всё запрошенное; pagination и artifact continuation не теряют строки. Нет PAT в logs/fixtures/tracebacks и cross-origin requests. Null отличается от absent. Refs проверяются по namespace и checksum. Snapshot partial не превращается в ok; diff не выводит недоказанные удаления. Mutations не reachable в v0.1. Повтор apply не дублирует подтверждённую запись; ambiguous write не retry. Все перечисленные checks входят в release gates, а не только в текст Skill.
## 10. Metadata discovery v0.2

`jiractl metadata create --project ID_OR_KEY [--issue-type ID]`: без issue type возвращает доступные issue types и нужные для выбора IDs; с issue type — create fields/required/allowed values. `jiractl metadata edit KEY_OR_ID` возвращает только edit metadata конкретной задачи. `jiractl metadata transitions KEY_OR_ID` возвращает доступные transition IDs, target statuses и transition fields. `jiractl metadata users --issue KEY_OR_ID --query TEXT` или `--project ID_OR_KEY` возвращает candidates без автоматического выбора; два scope flags взаимоисключающие. `jiractl metadata linktypes` возвращает ID и направленные labels link types.

Все metadata результаты ограничены общим output budget, пагинация/continuation сохраняется при необходимости. Metadata cache хранит instance/principal/context/checked_at/TTL; apply обновляет критичные данные независимо от обычного cache TTL. Для полного project discovery дополнительных commands v0.2 не обещает: пользователь/профиль задаёт project key, а doctor проверяет его scope только при явном задании.
