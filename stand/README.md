# Подготовка и проверка П3–П4

На каждом шаблоне нужны systemd, OpenSSH, iproute2, пользователи `vmlab` и `vmlab-agent`. В изолированной лаборатории разрешите агенту вход по открытому ключу и выполнение служебных команд через `sudo -n`. Закрытый ключ остаётся на хосте. Адаптер 1 — NAT, остальные — Intel PRO/1000 MT Desktop во внутренних сетях. Слева соединены Client и Network (`enp0s8`), справа — Network (`enp0s9`) и Server (`enp0s8`). Включите кабели. На Network оставьте тестовые интерфейсы без IP, моста и IP-forwarding. Нужны tcpdump, ethtool, setcap, setpriv, chrt, CMake и дерево ns-3.44 в `/home/vmlab/vmlab-stage1/ns-allinone-3.44/ns-3.44`. На конечных узлах нужны curl с поддержкой `%{json}` и ping, на Server также nginx и OpenSSL. Подготовьте HTTPS и Network по разделам ниже до создания выключенных снимков. Проверьте срок действия сертификата (45 дней).

## Автоматическая подготовка

`vmlab prepare --config lab-local.json` выполняет шаги этого раздела автоматически: передаёт `build-model.sh` и `vmlab-gateway.cc` на Network, сверяет SHA-256, собирает модель от пользователя `vmlab`, проверяет `--build-info` и хеши, затем сверяет ЦС на Client и Server и контрольный файл на Server. Установка файлов и запуск сборки выполняются через `sudo -n`, сама компиляция идёт в отдельном systemd-юните на Network; если SSH-сеанс прервётся, состояние юнита проверяется при следующем `prepare`. Ручные команды ниже остаются для первоначальной подготовки шаблонов, диагностики и приёмки П3–П4.

## Снимок Network

На целевом хосте с VirtualBox 7.2.6 при простое Network накапливалось отставание таймеров устройств. На шаблоне ALT Server 11.1 включите периодические прерывания таймера с помощью параметра ядра `nohz=off`.

1. Сохраните копии `/etc/sysconfig/grub2` и `/boot/grub/grub.cfg`. Добавьте `nohz=off` к существующим параметрам `GRUB_CMDLINE_LINUX_DEFAULT` в `/etc/sysconfig/grub2`. Обновите меню командой `sudo grub-mkconfig -o /boot/grub/grub.cfg`.
2. Перезагрузите Network. Команда `grep -w nohz=off /proc/cmdline` должна показать применённый параметр. Штатно выключите ВМ.
3. Создайте новый снимок Network. Впишите его UUID в `roles.network.snapshot` и задайте новое `name` в JSON конфигурации, если прежний проект уже развёрнут. Для проверки выполните `prepare` и проверьте `/proc/cmdline` нового клона.

## Сборка модели Network

Используйте [исходники ns-3.44](https://www.nsnam.org/releases/ns-3-44/) и компилятор C++20. Если дерево ns-3 ещё не настроено, выполните в его корне от пользователя `vmlab`:

```sh
./ns3 configure --build-profile=release --enable-modules=fd-net-device,internet,point-to-point
```

После успешного `inspect` перенесите `stand/build-model.sh` и `stand/vmlab-gateway.cc` через SCP в домашний каталог `vmlab-agent` на **клоне Network**. Используйте SSH-порт Network из вывода `inspect` и сверенный ED25519-отпечаток. У SCP порт задаётся через `-P`, у SSH через `-p`. В SSH-сеансе `vmlab-agent` выполните:

```sh
sudo -n /bin/sh -s -- "$HOME/build-model.sh" "$HOME/vmlab-gateway.cc" <<'ROOT'
set -eu
stage=/home/vmlab/vmlab-stage1
ns3="$stage/ns-allinone-3.44/ns-3.44"
install -o vmlab -g vmlab -m 0644 "$1" "$stage/build-model.sh"
install -o vmlab -g vmlab -m 0644 "$2" "$stage/vmlab-gateway.cc"
stat -c '%U:%G %a %n' "$ns3/scratch"
test "$(stat -c '%U:%G' "$ns3/scratch")" = vmlab:vmlab
for f in "$ns3/scratch/vmlab-gateway.cc" "$ns3/scratch/vmlab-build-source.h"; do
    if [ -e "$f" ]; then
        stat -c '%U:%G %a %n' "$f"
        test "$(stat -c '%U:%G' "$f")" = vmlab:vmlab
    fi
done
runuser -u vmlab -- env USER=vmlab LOGNAME=vmlab /bin/sh -s -- "$stage" "$ns3" <<'BUILD'
set -eu
id -un
printenv USER LOGNAME
sh "$1/build-model.sh" "$1/vmlab-gateway.cc" "$2"
BUILD
"$ns3/build/scratch/ns3.44-vmlab-gateway" --build-info
sha256sum "$ns3/scratch/vmlab-gateway.cc" "$ns3/build/scratch/ns3.44-vmlab-gateway"
ROOT
```

Если на клоне остался файл от прежней сборки под root, восстановите владельца `vmlab:vmlab` только у указанного файла и повторите проверку. Сама сборка выполняется от `vmlab`. ns-3 проверяет окружение, поэтому `USER` и `LOGNAME` заданы явно.

Скрипт встраивает SHA-256 исходника в программу. CLI сверяет его с SHA-256 копии сценария в `scratch` и сохраняет сведения о сборке и хеш исполняемого файла в манифесте. Обновляйте сборку на клоне, созданном из снимка П3–П4, перед контрольной попыткой и сериями A/B. CLI передаёт ID попытки и номер повтора. В ручной проверке номер по умолчанию равен 1.

Для запуска на целевой Network передайте `--left=enp0s8 --right=enp0s9 --delay-ms=0` или `--delay-ms=25`. Добавьте `--hard-limit-ms=1000`. Модель поднимает два шлюза и канал 10 Мбит/с в реальном времени. Сохраняйте журналы с параметрами из строки `ready`, код завершения и строку `stopped`. Для открытия raw-сокетов нужны права в госте. На тестовых интерфейсах нужны PROMISC и отключённые offload.

Для воспроизведения профиля П4 используйте приоритет процесса `SCHED_RR 5` внутри Network. Запустите из каталога сборки ns-3.44, подставляя 0 или 25 в `delay`:

```sh
delay=0
sudo chrt -r 5 ./build/scratch/ns3.44-vmlab-gateway \
  --left=enp0s8 --right=enp0s9 --delay-ms="$delay" \
  --duration-s=60 --hard-limit-ms=1000
```

## Подготовка контрольного файла HTTPS

На Server запустите `sh prepare-https.sh https` из `/home/vmlab/vmlab-stage1` пользователя `vmlab`. Аргумент указывает новый каталог. Скрипт создаёт локальный ЦС, сертификат для `lab.test`, файл `www/payload.bin` размером 10 МиБ и его манифест `payload.sha256`. Передайте на Client только публичный `CA.pem` и контрольную сумму. Ключи остаются в рабочем каталоге Server.

Для подготовленных шаблонов CLI ожидает `/home/vmlab/vmlab-stage1/https/CA.pem` на Server и `/home/vmlab/vmlab-stage1/CA.pem` на Client. До контрольной попытки выполните `sudo -n sha256sum` с соответствующим полным путём на каждом клоне и сравните хеши. На Server нагрузка лежит в `/home/vmlab/vmlab-stage1/https/www/payload.bin`.

Поместите `nginx.conf` в этот же каталог. Мастер nginx привязывает порт `10.20.20.20:443`, рабочие процессы обслуживают запросы от пользователя `vmlab`. При размещении каталога в `/home/vmlab/vmlab-stage1/https` на Server от root выполните:

```sh
dir=/home/vmlab/vmlab-stage1/https
systemd-run --unit=vmlab-control-https \
  /usr/sbin/nginx -e "$dir/error.log" -p "$dir/" -c "$dir/nginx.conf" \
  -g 'user vmlab; daemon off;'
```

Для локальной проверки на Server используйте `curl --noproxy '*' --cacert CA.pem --resolve lab.test:443:10.20.20.20 https://lab.test/payload.bin` с сохранением ответа в отдельный файл. Сравните размер и SHA-256 с исходной нагрузкой.

## Разбор измерений RTT

Для каждой пары сохраните штатный вывод английской локали `LC_ALL=C ping -D` по методике П4. Внутри каталога пары создайте подкаталоги `0` и `25`. Каждый содержит исходный `rtt.raw.log` и `ping.exit`, записанный сразу после завершения ping. Журналы модели и фактические параметры сохраняются вместе с парой.

Проверка трёх калибровочных пар на Python 3:

```sh
python3 stand/check-rtt.py --calibrate --csv calibration.csv calibration-1 calibration-2 calibration-3
```

Скрипт проверяет 10 уникальных ответов на каждый режим, печатает медианы, диапазоны RTT и разности, экспортирует значения каждой пробы в CSV. Код 0 означает попадание всех трёх разностей в 40–60 мс. Код 1 означает выход за пределы. Код 2 означает ошибку входных файлов или аргументов. По прошедшим парам зафиксируйте допуск и дату в паспорте до зачётной пары.

После фиксации допуска проверить зачётную пару отдельным вызовом. Здесь 10 мс — значение из паспорта:

```sh
python3 stand/check-rtt.py --fixed-tolerance-ms 10 --csv acceptance.csv acceptance
```

Обе команды создают новый CSV. Для повторного анализа укажите новое имя файла. При пропуске, дубликате или сбое повторите целую пару по методике П4 и сохраните исходные журналы обеих попыток.

## Приёмка

Команды PowerShell выполняйте из корня после [сборки и настройки](../README.md). Используйте отдельное имя проекта `$name` из `lab-local.json`. Сохраняйте команды, время, вывод и коды возврата. В паспорт запишите версии хоста, гостей и инструментов, UUID снимков и клонов, ресурсы, порты, MAC, IP и маршруты из `VBoxManage showvminfo`, `ip -br link`, `ip -br addr`, `ip route`, параметры модели и хеши файлов.

### П1–П2. Развёртывание

В отдельных копиях входных файлов по очереди задайте задержку −1 мс, потери 101% и отсутствующий шаблон. Проверьте копии командами `validate` и `up` с параметрами `--config` и `--plan`. Ожидается отказ до появления каталога проекта и клонов. Задержка 1 мс также выходит за границы профиля. С исходными файлами выполните команды ниже. Сразу после первого `up` ожидается прерывание. Сохраните UUID Client, проверьте его при восстановлении и сопоставьте все UUID с `VBoxManage list runningvms`.

```powershell
.\vmlab.exe validate --config lab-local.json --plan examples/control-a.json
.\vmlab.exe up --config lab-local.json --halt-after-first-clone
.\vmlab.exe up --config lab-local.json
.\vmlab.exe up --config lab-local.json
.\vmlab.exe prepare --config lab-local.json
.\vmlab.exe inspect --project $name
```

Ожидаются три строки `ssh=ready`. Для отрицательной проверки SSH используйте отдельный файл known_hosts с публичным ключом другой роли для адреса `[127.0.0.1]:ПОРТ` и `ssh -o StrictHostKeyChecking=yes -o UserKnownHostsFile=ФАЙЛ -p ПОРТ vmlab-agent@127.0.0.1 hostname`. Вход должен быть отклонён. В дальнейших сеансах используйте проверенные отпечатки шаблонов.

### П3. Путь HTTPS

В гостях от root настройте адреса и маршруты. На Client выполните `ip addr replace 10.10.10.10/24 dev enp0s8` и `ip route replace 10.20.20.0/24 via 10.10.10.1`. На Server выполните `ip addr replace 10.20.20.20/24 dev enp0s8` и `ip route replace 10.10.10.0/24 via 10.20.20.1`, запустите nginx командой выше. На Network для каждого тестового интерфейса `$nic` выполните `ip link set "$nic" promisc on` и `ethtool -K "$nic" rx off tx off tso off gso off gro off`.

Пройдите три фазы с отдельными каталогами. Запустите модель с задержкой 0 и дождитесь `ready`, после первой фазы остановите только модель сигналом TERM и дождитесь `stopped`, после второй запустите её заново. Для каждой фазы запустите два захвата на Network, подставив интерфейс и сторону.

```sh
tcpdump -i "$nic" -s 0 -w "$side.pcap" 'tcp port 443' 2>"$side.stderr.log"
```

Перед каждым обращением Client проверьте тот же URL локально на Server. В команде ниже для Server используйте его CA и адрес источника 10.20.20.20. Запускайте в отдельной папке без `set -e`.

```sh
curl -q -4 --http1.1 --noproxy '*' --interface 10.10.10.10 \
  --resolve lab.test:443:10.20.20.20 --cacert /home/vmlab/vmlab-stage1/CA.pem \
  --connect-timeout 10 --max-time 120 -w '%{json}\n' -o payload.bin \
  https://lab.test/payload.bin >curl.json 2>curl.stderr.log
echo $? >curl.exit
if test -f payload.bin; then wc -c <payload.bin; sha256sum payload.bin; fi
```

Остановите оба захвата через Ctrl+C. Сохраните счётчики tcpdump, журналы модели и nginx. На Server во всех фазах, на Client в первой и третьей нужны код 0, TLS без ошибок, HTTP 200, 10 485 760 байт и исходный SHA-256. В Wireshark примените `tcp.flags.syn == 1 && tcp.flags.ack == 0 && tcp.dstport == 443`. Сверьте адреса, порты и `tcp.seq_raw` на обеих сторонах. При выключенной модели ожидаются SYN только слева, ненулевой код curl и отсутствие TCP-соединения и HTTP-ответа.

### П4. RTT

Для каждой пары запустите модель сначала с 0, затем с 25 мс. После `ready` дождитесь успешной одиночной пробы ping для прогрева ARP. На Client в каталоге режима выполните команды ниже и остановите модель после блока.

```sh
sleep 1
LC_ALL=C ping -4 -n -D -I 10.10.10.10 -c 10 -i 1 -W 2 -s 56 10.20.20.20 >rtt.raw.log 2>rtt.stderr.log
echo $? >ping.exit
```

Перенесите журналы на хост. Выполните три калибровочные пары и затем отдельную зачётную по разделу «Разбор измерений RTT». Используйте зачётный CSV только при 10/10 ответах в каждом режиме и разнице медиан 50 ± 10 мс.

### Контроль и П5–П6. Измерения

```powershell
.\vmlab.exe run --project $name --plan examples/control-a.json
$control = Read-Host 'ID серии контроля'
.\vmlab.exe report --series $control --rtt acceptance.csv
$env:VMLAB_ATTEMPT = Read-Host 'Полный путь после succeeded'
go test -count=1 -tags integration ./internal/vmlab -run '^TestRecoveredPublishedAttemptIsAcceptedOnce$'
.\vmlab.exe demo --project $name --rtt acceptance.csv
$base = Read-Host 'ID снимка A'
$candidate = Read-Host 'ID снимка B'
.\vmlab.exe compare --base-snapshot $base --candidate-snapshot $candidate
```

Для контроля нужны 18 успешных проверок в `quality.json`, совпадающие SYN и полный поток в двух PCAP, нулевые потери захвата и исходный SHA-256. Пересчитайте Мбит/с как `8 × size_download / time_total / 1000000`. Сверьте ID и хеши манифестов с SQLite, фактические параметры с `effective.json`, прогрев с журналами. Сопоставьте первичные данные, HTML и CSV. Контроль должен быть отмечен как одиночное измерение. Для A и B нужны по два повтора, медиана каждой метрики равна полусумме двух значений. Сохраните ID и хеши снимков и сравнения.

### П7–П8. Восстановление и выключение

1. Запустите `run` с планом контроля. В другом PowerShell из того же каталога выполните `.\vmlab.exe status --series ID` и в состоянии `running` выполните `.\vmlab.exe stop --series ID`. Дождитесь `STOP_REQUESTED`. Сформируйте отчёт, затем выполните `.\vmlab.exe resume --series ID` и повторите отчёт. Старый снимок должен сохраниться, новый — учесть успешный повтор.
2. Запустите контроль с дополнительным флагом `--halt-during-collection`. Ожидается код 73. Новый `run` должен блокироваться до сверки через `resume`. Проверьте `COLLECTION_INCOMPLETE`, сохранность доступных файлов и новый Attempt при том же Run в обоих сценариях. В отдельной копии данных повредите файл успешной попытки и убедитесь, что отчёт отклоняет комплект.
3. Выполните `.\vmlab.exe down --project $name`. Проверьте `poweroff` и прежние UUID. Повторите команду сравнения по снимкам, сопоставьте SHA-256 обоих `compare.html` и обоих `compare.csv` через `Get-FileHash`.
4. Для проверки удаления выполните `.\vmlab.exe destroy --project $name`, введите `no` и проверьте сохранность ВМ. Только после сверки плана и разрешения на удаление повторите команду и введите имя проекта. Проверьте освобождение портов, удаление только его клонов и дисков, сохранность шаблонов, остальных ВМ, исходных файлов и отчётов.
