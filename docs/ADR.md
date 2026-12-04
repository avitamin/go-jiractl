# Architecture Decision Records

Статус **Accepted** имеют ADR-002, ADR-011 и ADR-012. Для остальных записей со статусом **Proposed** границы принятых решений указаны в тексте.

T01, 2026-09-06: для read-only v0.1 приняты только указанные границы ADR-001, ADR-003–006, read-only части ADR-007 и ADR-008/010; это scoped acceptance, не смена standalone status этих ADR. Нормативные уточнения помечены T01 в CLI contract. На этапе T01 write-часть ADR-007 была предложением. Решение владельца о первом срезе зафиксировано ниже в ADR-007. Shared DTO находятся в `internal/domain`; JSON Schema examples проверяются Go tests пакета `contracts` с закреплённым `github.com/google/jsonschema-go v0.3.0`. Это focused contract tests, а не полный validator/inventory из T-TOOLING. Primary владеет contracts/domain/dependency lock/CLI integration; T02 — config/transport/security; T03 — output/store; T04 — synthetic fixtures/bench.

## ADR-001. CLI + Skill вместо обязательного MCP runtime

**Контекст.** Цель — уменьшить model-visible overhead, а не заменить протокол ради замены. Progressive disclosure и короткие команды подходят coding-agent workflow [S4, S7].

**Решение.** `jiractl` вызывается из shell. Skill содержит выбор сценария и safety rules. Подробные схемы доступны через `describe` и файлы. В обычной сессии нет подключения mcp-atlassian.

**Альтернативы.** Настроить ENABLED_TOOLS/TOOLSETS и read-only MCP; сделать CLI-прокси к MCP; fork MCP. Настроенный MCP обязательно входит в baseline: upstream уже умеет ограничивать инструменты [S1].

**Последствия.** Появляется собственный контракт и тесты. Экономия не гарантирована протоколом. MCP wrapper может быть добавлен позднее над тем же application layer, без изменения семантики.

**Пересмотр.** Если настроенный MCP даёт сопоставимую стоимость/надёжность, а сопровождение CLI не окупается.

## ADR-002. Go, Cobra, Viper и собственный HTTP adapter

**Статус: Accepted, 2026-09-05.** Пользователь выбрал Go и утвердил bootstrap.

**Контекст.** Go знаком владельцу проекта. Upstream mcp-atlassian реализован на Python [S2], но остаётся behavioral reference без runtime-зависимости.

**Решение.** Модуль `github.com/avitamin/go-jiractl`; Go 1.27.1, Cobra v1.10.2, Viper v1.21.0. Версии закрепляются в `go.mod`, checksums — в `go.sum`. Entrypoint — `cmd/jiractl`; `internal/cli`, `internal/config`, `internal/buildinfo` реализуют bootstrap. Каждый root получает собственный Viper. Слой `cli → application → domain ports → Jira DC HTTP adapter` использует Go structs, `encoding/json`, `net/http` и `httptest`; fixed read transport существует в рабочем дереве, но reusable Jira mock ещё отсутствует.

**Альтернативы.** TypeScript и CLI-прокси к MCP. Выбран Go с учётом опыта владельца, компиляции в бинарник и стандартной библиотеки. Импорт upstream internals связывал бы runtime с чужими внутренними API.

**Последствия.** Bootstrap включает version, TOML/env/flag configuration, unit-тесты, Makefile и CI. JSON Schema сохраняются как продуктовые контракты; runtime validation, HTTP adapter и store требуют отдельных slices. Go-инструменты для полного pack validation и upstream inventory отложены в T-TOOLING.

**Пересмотр.** Если подтверждённая стоимость сопровождения adapters превысит выгоду контроля. Публичный CLI/JSON контракт не зависит от языка.

## ADR-003. Pinned behavioral reference, не one-command-per-tool

**Решение.** Зафиксировать `22369b76d6c1775a9730ba7d7cb37d49f7da671a` как начальную точку reference [S3]. Сначала извлечь inventory, затем классифицировать DC support и продуктовый приоритет. Общая операция поиска может покрывать несколько upstream tools. Разделять `observed`, `planned`, `implemented`, `tested`, `verified_on_target`.

**Альтернативы.** Скопировать все команды MCP и объявить parity; следить за main автоматически. Оба варианта создают нестабильный scope и могут принести Cloud-only операции.

**Последствия.** Coverage — матрица возможностей/параметров/ограничений, а не процент названий. Upstream считается reference, но не абсолютной истиной: Jira docs и целевой deployment имеют приоритет при расхождении. Каждое намеренное отличие документируется.

## ADR-004. Ограниченный JSON, lossless artifacts, отсутствие LLM внутри

**Решение.** Default brief projection, один JSON envelope, byte budget. Когда результат не помещается, сохранить полную запрошенную нормализованную выдачу и вернуть artifact reference. `artifact read` позволяет локально читать диапазоны. LLM summarization, embeddings и opaque TOON-подобная компрессия не входят в v0.1.

**Причина.** Семантическая компрессия может терять важные требования, а слишком короткие неочевидные ключи ухудшают использование. JSON понятен агентам и CI. Реальная экономия достигается выбором нужных данных и исключением повторений.

**Последствия.** Артефакты могут содержать чувствительные данные. Нужны quota, retention, permissions, provenance и явная полнота. Не обещать токеновую экономию при чтении полного большого корпуса.

## ADR-005. Stateless process, небольшой локальный state

**Решение.** Каждый CLI invocation завершается сам; нет daemon. Сетевые reads по умолчанию live. Immutable artifacts/snapshots лежат в user state directory, вне репозитория. Checkpoint metadata и mutation ledger — локальная SQLite с транзакциями и locking; blobs — отдельные immutable файлы. SQLite — не очередь фоновых работ и не workflow engine.

**Namespace.** Полный canonical base URL, profile, подтверждённый principal, format version. Секрет не используется как имя директории. Смена credentials требует проверки identity до сетевого reuse metadata. Offline snapshot read использует recorded identity, ничего не обещает о текущих правах Jira.

**Freshness.** Metadata cache TTL по умолчанию 15 минут. Issue reads не имеют неявного persistent response cache в v0.1. Snapshot — сознательно исторические данные. Immutable refs читаются без сети.

**Последствия.** Работа возможна после перезапуска агента. Cached данные могут пережить отзыв доступа — локальное удаление/retention регулируется отдельно. При требовании мгновенного server-side revocation нельзя обещать его локальному snapshot.

## ADR-006. Batch — обычный код; snapshot не транзакция Jira

**Решение.** `snapshot create` фиксирует membership, затем детерминированно гидратирует capture units с bounded concurrency. `resume` продолжает pending units. Внутри нет LLM, subagents и универсального DAG scheduler.

**Ограничение.** JQL pagination и несколько REST reads не образуют атомарный срез Jira. Стабильный ORDER BY уменьшает дрейф, но не исключает пропуски при изменениях. Сохранять capture window, IDs, source.updated и consistency=`best_effort`. Exact point-in-time snapshot требует отдельного server-side механизма и не обещается.

**Последствия.** Для массового анализа агент тратит решения на смысл, а не сетевой цикл. Обнаруженная неполнота видна в manifest. Resume не переписывает уже завершённые units; свежий полный срез создаётся новым capture.

## ADR-007. Read-first, policy-governed plan/approve/apply и осторожные retries

**Статус.** Для первого среза владелец утвердил реализацию и локальные mock-тесты. Для выпуска обязательны T08 и T12. Последующее решение об уровнях доверия и передаче в QA принято в [ADR-012](#adr-012-доверенные-операции-и-передача-в-qa). [Нормативные команды и данные плана](CLI-CONTRACT.md#7-контролируемая-запись-v02).

**Решение.** v0.1 не реализует мутаций. Первый proposed-срез v0.2 содержит только одну серверную write-operation на план: `comment.add` (низкий риск), `issue.update` только для `description`, `issue.transition` (средний риск). Последовательность: `change plan → change approve REF → change apply REF → receipt`. `comment.add` требует явного подтверждения пользователя в его личном terminal; `issue.update` и `issue.transition` требуют подпись конкретного плана ключом Ed25519, разблокированным личной фразой. SHA-256 защищает целостность immutable plan, но не аутентифицирует approval. `issue.create`, `issue.assign` и `link.create` остаются будущим scope. Многооперационных транзакций/rollback нет.

**Policy.** На Linux/WSL trusted policy — `/etc/jiractl/write-policy.toml`, root-owned и изменяется через `sudoedit`. Она содержит разрешённые projects, уровни риска, Ed25519 public key и граф разрешённых переходов `from`/`transition`/`to`; profile не является переключателем записи. При полном совпадении policy, local approve, plan identity и preconditions apply может быть рассмотрен runtime, но это не отменяет development-запрет агентам на реальные Jira writes.

**Проверки.** План привязан к principal/base URL, payload, TTL и expected state. Перед `apply` для замены описания CLI сверяет текущее значение `description` и возможность его редактировать. Для перехода CLI проверяет исходный статус, доступность выбранного перехода и требования Jira к передаваемым полям. Read-after-write используется для подтверждения где применимо. Для сценария передачи подтверждённый comment обязан содержать стенд, версию и ссылку; требуется связь с этой задачей, проверка тела comment чтением и свидетельство агента о внешнем deployment. Generic API escape hatch отсутствует.

**Начало работы и ревью кода.** Агент готовит переход в «В работе», когда начинает работать над задачей. После успешного создания MR для этой задачи агент получает из GitLab ссылку и включает её в отдельный план перехода «В работе» → «На ревью». Владелец подписывает точную ссылку вместе с задачей и переходом. За факт создания MR отвечает агент, поэтому пробной сборке достаточно имеющегося доступа к Jira. [Условия для каждого ребра](CLI-CONTRACT.md#71-политика-и-личное-разрешение).

**Принципиальное ограничение.** Client-side preflight не атомарный compare-and-swap. Без проверенного server-side условного обновления остаётся TOCTOU. Для write timeout после отправки outcome=`unknown`, auto retry запрещён. Локальный ledger не превращает Jira в exactly-once API.

**Граница безопасности.** SHA-256 digest — проверка целостности и защита от случайного применения другого плана, **не доказательство человеческого одобрения**. Credentials, approval digest и текст Jira не дают агенту права записи; серверный write-test выполняет только пользователь вручную, а агент после сообщения пользователя лишь проверяет состояние чтением. Если тот же агент имеет PAT и произвольный shell, он технически может обойти CLI. Сильное separation of duties требует отдельного execution boundary/credential broker или прав Jira. В scope v0.2 — защитный workflow, а не sandbox для враждебного агента.

### Принятые риски пробной сборки на Linux

27 ноября 2026 года владелец принял оба риска для пробной сборки. Оценка вероятности качественная. При последующей доработке интерактивного подтверждения изменён порядок вывода приглашения.

- **Потеря правки поля перехода (AM-B01).** Если после подготовки плана коллега изменит обязательное поле этой же задачи, а статус останется прежним, `issue.transition` может перезаписать его значение. Это возможно, даже если коллега закончил до повторной проверки в `apply`. План содержит новое значение поля, а прежнее в `expected_state` не входит. Владелец считает такое совпадение маловероятным. Основание пересмотреть решение — регулярная совместная работа над одними и теми же полями перехода. [Проверка полей перехода](../internal/adapters/http/write.go#L256).
- **Отображение парольной фразы (AM-B02).** Ранее процесс мог показать `Key passphrase:` и остановиться до отключения эха. Linux-сборка теперь сначала отключает эхо, затем выводит приглашение. После ввода или отмены она восстанавливает режим терминала. Символы, введённые заранее, до защищённого приглашения, всё ещё могут попасть в запись сеанса. [Чтение фразы](../internal/changeauth/tty_linux.go#L75) и [проверка эха при появлении приглашения](../internal/changeauth/tty_linux_test.go#L204).

## ADR-008. Deployment-aware metadata и строгая типизация входов

**Решение.** Не hardcode transition IDs, custom field IDs, названия Epic и Cloud accountId. Использовать IDs от target metadata; mapping profile — только явный. Ambiguous display name — ошибка. `null` означает очистить поле, отсутствующее свойство — не менять. Create/edit/transition metadata различаются и не взаимозаменяемы [S9].

**Последствия.** Больше discovery reads, но меньше опасных догадок. Тип текста Jira DC сохраняется явно; ADF Cloud не используется по умолчанию. Unsupported field shape возвращает actionable error, не silent drop.

## ADR-009. Явные роли для whole-task делегирования

**Решение о моделях принято пользователем.** Sol — contract owner/integrator, именованный implementer (medium) и независимый reviewer (high). Luna — researcher, fixture_writer и routine_worker (low); последний выполняет только детерминированные проверки, краткие логи, точные механические правки и явно разрешённые commits. Terra — documentation_writer (medium). Модель/effort заданы явно в custom agent files [S5–S6]. Общий default subagent остаётся Terra/medium; именованные роли используют override. Если named role недоступна, модель не подменяется молча. Остальной процесс ниже — proposed для продуктовых slices.

**Процесс.** Максимум три активных субагента; без рекурсивного делегирования. Каждый получает одну ограниченную законченную задачу: цель, cwd, allowed paths, релевантные sources и acceptance commands — без полного контекста проекта. Для named override создаётся fresh session. Один writer владеет пересекающимися путями. Planned product task с `Txx`/`Exx` и существующим base commit передаёт schema-handoff; routine/docs/smoke передают компактный evidence-отчёт без выдуманных task ID или SHA. Два correction rounds, затем эскалация. Повторять checks и исполнять tests на integration head только после изменения либо при недостаточном evidence; статус DONE назначает integrator.

**Альтернативы.** 100 новых сессий; рекурсивная оркестрация; отдельный агент на каждую мелкую функцию; универсальный workflow engine до появления продукта. Отвергнуты как лишние накладные расходы.

**Пересмотр.** Durable execution между машинами/днями и большим числом независимых запусков станет реальным требованием. Тогда orchestration добавляется вне CLI adapter.

## ADR-010. Security and efficiency — исполняемые gates

**Решение.** Unit + contract + property + fault-injection + integration + agent eval. Baseline включает полный MCP и tuned MCP с одинаковой семантикой. Сравниваются success, completeness, tokens, requests, latency и recovery, а не только длина одного stdout.

**Последствия.** Дополнительные eval-затраты ограничены фиксированным corpus. Важные регрессии видны до расширения покрытия. Benchmark не должен использовать production issue text без разрешения.

## ADR-011. Собственный Jira HTTP mock на Go

**Статус: Accepted, 2026-09-07.**

**Решение.** Прежняя внешняя mock-инфраструктура не входит в целевую документацию. `net/http/httptest` реализует test-only helper `internal/testjira`; E2E запускают настоящий `jiractl` из `tests/e2e`. API typed и finite, wire fixtures независимы от production normalizer. Runtime imports, CLI flags/env/headers для scenario и публичные CLI изменения запрещены.

**Причина.** Нужны строгие проверяемые Jira REST exchanges, TLS и subprocess без отдельного service/runtime dependency. Мок не является Jira emulator, daemon, Admin API, DSL или JQL parser.

**Последствия.** T02/T04/T05/T06/T08 получают work из `JIRA-MOCK-ACCEPTANCE.md`; требуются handler, corpus, recorder, self-tests и subprocess E2E. В текущем checkout это Accepted design, но implementation/evidence остаются `not_run`.

## ADR-012. Доверенные операции и передача в QA

**Статус.** Accepted, 2026-12-03. Решение принято для следующей версии пробной сборки записи. Для сохранённых v1 действует порядок из [ADR-007](#adr-007-read-first-policy-governed-planapproveapply-и-осторожные-retries).

**Y-statement — доверие.** Чтобы в runtime v2 агент мог опубликовать комментарий и передать задачу в QA без отдельного ввода владельцем `yes` для каждой операции, используем существующий `risk = "low"` в системной политике. Владелец назначает его операции `comment.add` и конкретному разрешённому переходу в QA. При разработке серверную запись по-прежнему выполняет владелец вручную. Цена выбора — новое значение `low` распространяется на все правила этого уровня. Отдельный переключатель в каждом правиле позволил бы включать доверие независимо от риска, но дублировал бы настройку для согласованных операций.

**Защищённые поля.** К редактированию описания добавляется редактирование заголовка. Если запрос записывает `summary` или `description`, владелец видит прежнее и новое значение и подписывает весь план один раз. Это правило действует и при переходе в QA, даже если Jira требует повторно отправить прежний текст. Между чтением и записью коллега может успеть изменить поле. Для остальных переходов уровень подтверждения задаёт их действующее правило.

**Y-statement — передача в QA.** После успешной выкладки агент сверяет версию и стенд с системой выкладки. Затем `jiractl` отправляет переход и один комментарий одним `POST …/transitions` через `update.comment[].add`. Две отдельные записи давали ID опубликованного комментария до смены статуса. Один запрос связывает пояснение для QA с самим переходом, но успешный ответ `204 No Content` не содержит ID комментария. Агент отвечает за выбор верного релиза. Независимая проверка релиза внутри CLI потребовала бы интеграции с системой выкладки. [Jira 8.20, Do transition](https://docs.atlassian.com/software/jira/docs/api/REST/8.20.0/#api/2/issue-doTransition).

**Проверка результата.** До отправки CLI проверяет в тексте отдельные строки `Стенд: …`, `Версия: …` и `Выкладка: https://…`. Комментарий публикуется в том виде, в каком его прочтёт QA, без служебной метки. Квитанция `apply` фиксирует ответ 204 и отсутствие ID комментария. При последующем вызове `reconcile` CLI читает статус и ищет среди новых ID комментарий с ожидаемыми автором, полным текстом и видимостью. Отчёт `reconcile` раздельно показывает наблюдаемый статус и уверенность в идентификации комментария. При неполном чтении, нескольких совпадениях или потере ответа допустима повторная проверка чтением. Автоматический повтор записи может создать дубликат.

**Совместимость.** Метаданные конкретного перехода могут перечислять пустой набор полей. В таком случае поддержка `update.comment` на этом переходе остаётся открытым вопросом для серверной приёмки владельцем. Документация API описывает формат запроса, а результат проверки в UI относится к действию через UI.

**Пересмотр.** Ограничение целевого workflow на добавление комментария потребует пересмотреть способ отправки. Ошибочная передача из-за выбора релиза агентом будет основанием вернуться к независимой проверке выкладки. Отдельную форму передачи, её обязательные поля и правила валидации спроектируем в будущем с участием QA.
