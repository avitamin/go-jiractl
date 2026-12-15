# jiractl — Jira Context Interface

CLI для чтения self-hosted Jira. Обычная сборка умеет искать и читать задачи, сохранять ответы и снимки локально. Для Linux существует отдельная пробная сборка, в которой владелец может разрешить публикацию комментария, изменение заголовка и описания, а также переход статуса с комментарием для QA.

## Сборка и проверка

```sh
make check
make build-write-preview
./build/jiractl version
./build/v0.2/jiractl change --help
python3 tests/e2e/write_preview_smoke.py build/v0.2/jiractl
```

Версия Go указана в `go.mod`. Команда `make check` запускает тесты хуков, gofmt, vet, Go-тесты, race detector, тесты обеих конфигураций CLI, проверку зависимостей и сборку. Сквозной тест записи использует синтетическую Jira в изолированном окружении Linux. Подробности приведены в [результатах локальных проверок](evidence/write-preview.md).

## Профиль Jira и подтверждение записи

Имя профиля и путь к TOML задаются через `--profile` и `--config`. В профиле указывают Jira URL и имя переменной окружения с PAT. Владелец задаёт права записи отдельно в `/etc/jiractl/write-policy.toml`. [Пример профиля](examples/profile.toml), [пример политики](examples/write-policy.toml).

На каждое действие агент готовит план. Доверенный `low` в runtime v2 допускает `apply` без TTY, а изменение `summary` или `description` требует подписи `medium`. Политика может разрешить агенту взять свободную задачу на текущую Jira-учётную запись и передать назначенную ему задачу на ревью с подтверждённым GitLab MR. В режиме `comment_first` одна подпись `medium` разрешает публикацию и проверку комментария перед отдельным переходом в QA. [Руководство владельца](docs/jira-write-preview.md). Для живой проверки маршрута см. [правила разработки](#jira-и-агенты-при-разработке).

## Документы

| Документ | Назначение |
|---|---|
| [Documentation guide](docs/repo-documentation-guide.md) | Владельцы тем, источники, проверки и стиль |
| [Commit guide](docs/repo-commit-guide.md) | Conventional Commits, ветки, staging и проверки |
| [PRD](docs/PRD.md) | Scope будущего Jira-клиента |
| [CLI contract](docs/CLI-CONTRACT.md) | Нормативный proposed публичный интерфейс; код не меняет его статус |
| [ADR](docs/ADR.md) | Принятый Go-стек и proposed архитектура продукта |
| [Implementation plan](docs/IMPLEMENTATION-PLAN.md) | Proposed slices, implementation progress и release gates |
| [Coverage](docs/COVERAGE.md) | Pinned reference и ограничения inventory |
| [Evaluation](docs/EVALUATION.md) | План сравнения с обычным и настроенным MCP |
| [SOURCES](docs/SOURCES.md) | Первичные источники и evidence gaps |
| [Jira mock design](docs/JIRA-MOCK.md) | Принятая архитектура test-only Jira wire mock |
| [Jira mock acceptance matrix](docs/JIRA-MOCK-ACCEPTANCE.md) | JM-A dispositions и planned self-test/subprocess E2E |
| [Deployment preflight](docs/deployment-profile.md) | Целевая версия и открытые вопросы проверки окружения |
| [Codex bootstrap](prompts/BOOTSTRAP.md) | Исходное задание на read-only v0.1; не release verdict |

`contracts/` содержит JSON Schema, каталог команд и reference pin. `planning/` — граф задач и coverage seed. Репозиторий поставляет [jira-context](skill/jira-context/SKILL.md). После проверки команд установленной сборки через `jiractl describe COMMAND_ID` и тестов чтения скопируйте весь каталог `skill/jira-context` вместе с `references/` в `~/.agents/skills/jira-context`. Проверьте совпадение через `diff -qr skill/jira-context ~/.agents/skills/jira-context`. Для записи требуется preview с поддержкой нужной операции.

Integrator — Sol. Именованные whole-task роли: routine_worker — Luna/low (детерминированные проверки, краткие логи, точные механические правки и явно разрешённый commit); documentation_writer — Terra/medium; implementer — Sol/medium; reviewer — Sol/high; researcher и fixture_writer — Luna/low. Общий default subagent остаётся Terra/medium; при недоступности named role модель не подменяется молча. Не более трёх активных субагентов, без рекурсивного делегирования и с одним writer для пересекающихся путей.

## Jira и агенты при разработке

По умолчанию агент читает Jira. По поручению работать над конкретной задачей основной агент может выполнить старт и ревью с MR по правилам low. Для QA владелец подтверждает прохождение ревью и подписывает medium-план с комментарием. Агент применяет его и сверяет результат. [Границы полномочий](AGENTS.md) и [порядок действий](skill/jira-context/references/changes.md). Ручная приёмка выпуска T12 остаётся отдельной процедурой.

Генератор без аргументов сохраняет режим только чтения. Для работы с переходами владелец может добавить `--workflow` к вызову генератора ниже. Тогда хук пропускает к обычным проверкам среды только одну дополнительную форму команды — абсолютный путь к `~/.local/share/jiractl/write-preview/bin/jiractl` и `change apply p_<32 символа 0–9 или a–f>`. Путь подставляют полностью, без тильды. Флаги, обёртки и составные команды не допускаются. Хук не проверяет содержимое плана или полномочия агента. Агент сверяет поручение и план, CLI проверяет правило, состояние и подпись. `change approve` остаётся за владельцем.

Проектные [hooks](.codex/hooks.json) вызывают [обработчик](scripts/jira_read_only_hook.py) на Python 3.10+ со стандартной библиотекой; проверка — `make hooks-test` (также входит в `make check`). `SessionStart`/`SubagentStart` напоминают правило, `PreToolUse` блокирует распознаваемые запрещённые или неизвестные Jira-вызовы. Обработчик не читает environment credentials, не обращается к сети и не сохраняет аргументы. Ошибки обработчика возвращают deny; ошибка запуска команды обёрнута в exit 2. Таймаут/незапуск самим Codex остаются ограничением.

Начальный MCP allowlist: точные `jira_get_issue`, `jira_search`, `jira_get_project_issues` после MCP-префикса. Это классификация по published reference в coverage seed, не подтверждение поддержки target Jira; общего разрешения `get_*` нет. jiractl проверяется по явному списку read/local-команд нормативного каталога; planned-команды остаются proposed. Прямые HTTP-команды с явными Jira-маркерами (Jira в адресе, `/rest/api/`, `/rest/agile/`, `/rest/servicedeskapi/`, ссылки на `JIRA_*`/`JIRACTL_*`) блокируются даже для чтения: использовать разрешённый интерфейс. Неизвестные хосты/aliases и скрытые адреса не распознаются надёжно. Команды Git и Go с Jira-маркерами в аргументах тоже могут получить отказ, в том числе точечный staging. Для сборки и тестов используйте `make build` и `make test`. При отказе staging пользователь может добавить выбранные файлы вручную. Code mode проверяется на уровне вложенных поддерживаемых tool calls.

Локальная установка (Linux/macOS, из корня доверенного checkout, до запуска Codex):

```sh
hook_dir=$(mktemp -d /tmp/jiractl-hooks.XXXXXX)
python3 scripts/configure_dev_hooks.py > "$hook_dir/hooks.json" &&
  cp -- "$hook_dir/hooks.json" .codex/hooks.json
```

Конфигурация в Git — шаблон. Генератор проверяет три определения, сохраняет дополнительные настройки и закрепляет абсолютный путь к обработчику текущего checkout с shell quoting. Если определение уже настроено для другого пути или изменено вручную, генератор останавливается до копирования. Локальную копию с абсолютным путём исключайте из коммитов. После установки проверьте путь в новой сессии Codex и доверьте определения через `/hooks`. После переноса checkout пользователь восстанавливает три команды из шаблона Git, сохраняя остальные настройки, и повторяет установку в обычном терминале до запуска Codex. До установки и выдачи trust активная защита хуком не подтверждена.

После trust попросите запустить `./build/jiractl __hook_probe__`. Ожидается отказ хука до запуска CLI. Ошибка неизвестной команды от самого bootstrap указывает только на работу CLI.

Это не абсолютная изоляция и не подтверждение активного enforcement. Согласно [документации Codex](https://learn.chatgpt.com/docs/hooks#tool-coverage), arbitrary code, последующий `write_stdin` и неподдержанные tool paths остаются ограничениями. Недоверенный, отключённый или не запустившийся hook не защищает.

## Границы и оставшиеся работы

T08 остаётся условием выпуска. Сравнение с MCP и проверка на WSL отложены. Для T12 владелец вручную выполняет запись по инструкции, после чего результат проверяется чтением. [План реализации](docs/IMPLEMENTATION-PLAN.md).

Устаревшие pack artifacts, перечислявшиеся в раннем bootstrap, отсутствуют в текущем дереве. Их отсутствие не является evidence для Go-кода и само по себе не закрывает product gates. Staging и commit требуют явного запроса пользователя; push требует отдельного запроса.

Для разрешённого read-only тестирования Jira можно использовать уже существующие `JIRA_*` environment variables: только чтение, без вывода значений и без сохранения секретов или payloads в repository, prompts, logs либо fixtures. Это разрешение не реализует bootstrap support `JIRA_*` и не меняет `JIRACTL_*` precedence; имена, aliases и endpoints не угадываются.
