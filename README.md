# ДЗ1. Конкурентный анализатор событий VM NS3 Lab

VM NS3 Lab измеряет HTTPS-загрузку через модель ns-3. Команда `vmlab-events` анализирует JSONL-события завершённых попыток, выявляет изменение файла по SHA-256 и связывает успешную загрузку с неполным сетевым захватом. Для контрольного прогона достаточно одной учебной ВМ с ALT Linux.

## Сборка и тесты на ALT

Из корня репозитория. Нужны Go 1.26 или новее, Python 3 и GNU coreutils с `/usr/bin/sha256sum`. Для тестов с детектором гонок нужны GCC и включённый CGO.

```bash
work=$(mktemp -d)
go build -o "$work/vmlab-events" ./cmd/vmlab-events
CGO_ENABLED=1 go test -count=1 -race -v ./cmd/vmlab-events
```

## Запуск на контрольных данных

Генератор создаёт тестовые артефакты и выводит JSONL. Первый прогон читает файл с одним исполнителем, второй читает стандартный ввод с четырьмя. Параметр `-root` задаёт рабочий каталог для проверки артефактов. Лимит строки в 512 байт выбран для проверки отклонения слишком длинной записи в этом наборе.

```bash
python3 homework/dz1/events.py control "$work/artifacts" > "$work/control.jsonl"

"$work/vmlab-events" -root "$work/artifacts" -max-line 512 -workers 1 \
  -input "$work/control.jsonl" > "$work/report.1.jsonl"
"$work/vmlab-events" -root "$work/artifacts" -max-line 512 -workers 4 \
  < "$work/control.jsonl" > "$work/report.4.jsonl"

cmp "$work/report.1.jsonl" "$work/report.4.jsonl"
cmp homework/dz1/control-report.jsonl "$work/report.1.jsonl"
cat "$work/report.1.jsonl"
```

Обе команды `cmp` завершаются с кодом 0. В отчёте ожидаются два срабатывания и статус `complete`. Принято 8 записей. По одному разу учитываются дубликат, запоздавшее событие, повреждённый JSON и строка сверх лимита.

- [Генератор контрольных данных](homework/dz1/events.py)
- [Фактический контрольный отчёт](homework/dz1/control-report.jsonl)
- [Схемы событий, проверки и результаты замеров](homework/dz1/README.md)
