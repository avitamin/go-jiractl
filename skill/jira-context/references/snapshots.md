# Снимки задач

Для воспроизводимого сбора сохраните JQL в файл или передайте список ключей через `--keys-file PATH` вместо `--jql-file PATH`. Ограничьте число задач и выберите нужные поля и секции. Набор `analysis` сам по себе не включает комментарии.

```bash
jiractl snapshot create --jql-file PATH --max-issues 100 --preset analysis --sections comments --max-comments-per-issue 1000
```

Сохраните обе ссылки. Для продолжения неполного сбора используйте `jiractl snapshot resume RUN_REF`. Ранее полученный снимок останется неизменным. Для локального чтения и сравнения используйте ссылки на сами снимки.

```bash
jiractl snapshot read SNAPSHOT_REF --issue KEY --section description
jiractl snapshot diff BEFORE AFTER --fields status,assignee
```

При `selection_complete=false`, `limited_by=user` и `capture_complete=true` полностью собрана только выбранная часть выдачи. При `capture_complete=false` перечислите пробелы. Перед сравнением проверьте совместимость источников, состав полей и полноту обеих выборок. Отсутствие задачи в частичном снимке не доказывает её удаление.

Указывайте ссылку на снимок, ключ задачи, поле или секцию и время наблюдения. Сбор занимает время, поэтому значения разных задач могли быть прочитаны в разные моменты. Перед изменением задачи перечитайте её в Jira.
