# Установка стека выхода: mihomo + proxprobe + providermux

Три процесса дают шлюзу сменный выход: ядро `mihomo` держит узлы, `proxprobe`
собирает и проверяет их, `providermux` ходит через ядро и переключает узел,
когда провайдер отказывает по квоте. Ни один из них не «подтягивает»
остальные: связь — это значения, а не поиск. Ниже — эти значения, установка на
NixOS и на остальных дистрибутивах, проверка и разбор типовых расхождений.

## Контракт

| Что | Значение | Кто пишет | Кто читает |
| --- | --- | --- | --- |
| mixed-порт ядра | `127.0.0.1:7891` | proxprobe (`config.yaml`) | шлюз (`transport_settings.url`) |
| HTTP-API ядра | `127.0.0.1:9091` | proxprobe + флаг ядра | шлюз (`rotation.controller`) |
| порт проверки | `127.0.0.1:17891` | proxprobe | ядро (listener `probe`) |
| группа выхода | `egress` | proxprobe | шлюз (`rotation.group`) |
| группа проверки | `probe` | proxprobe | ядро (listener) |
| состояние шлюза | `~/.config/providermux/config.json` | панель, `providermux config` | шлюз |
| подписки | `~/.config/providermux/subscriptions.json` | панель | шлюз → `sources.yaml` |
| профиль ядра | `<egress.dir>/config.yaml` | proxprobe | mihomo |
| вызов сборщика | `proxprobe --check=… --state-dir DIR --mihomo DIR --out DIR --config FILE --dedupe …` | шлюз | proxprobe |

Правила, без которых контракт рассыпается:

- `egress_refresh.command` — абсолютный путь или имя, которое демон найдёт в
  своём `PATH`. Поиска по интерактивному окружению и предварительной проверки
  нет: ошибка видна только в журнале при первом прогоне.
- `egress_refresh.out` обязан совпадать с каталогом ядра: контроллер принимает
  только пути внутри своих `SAFE_PATHS`.
- `config.json` — состояние, а не конфигурация Nix. Модуль его не создаёт и не
  перезаписывает.
- Обновлением владеет демон. Второй таймер поверх `egress_refresh` перезапускает
  ядро и рвёт живые туннели.
- `subscriptions.json` пишется с правами `0600`: адрес подписки — учётные данные.

## NixOS

Пример общий: имена опций совпадают, значения подставьте свои. Конфиг хоста
здесь не показан намеренно — в нём есть локальные решения, которые не являются
частью контракта.

### 1. Подключить flake и модуль

```nix
{
  inputs.providermux.url = "github:kyomufs/providermux";

  outputs = { self, nixpkgs, providermux, ... }: {
    nixosConfigurations.example = nixpkgs.lib.nixosSystem {
      modules = [
        providermux.nixosModules.default
        ./configuration.nix
      ];
    };
  };
}
```

### 2. Включить три части

```nix
{
  services.proxprobe.enable = true;
  # Ядро нужно и другим клиентам — тогда ставьте его отдельным модулем
  # services.mihomo и не включайте installCore.
  services.proxprobe.installCore = true;

  services.providermux = {
    enable = true;
    autostart = true;          # юнит в default.target; на headless ещё linger
    linger = true;

    egress = {
      enable = true;           # юнит mihomo-egress
      controller = "http://127.0.0.1:9091";
      refresh.enable = false;  # обновлением владеет демон, не таймер
    };
  };
}
```

`services.proxprobe` ставит бинарь и, с `installCore`, ядро; юнита у него нет.
`services.providermux.egress` поднимает ядро на профиле из `egress.dir` и
передаёт ему `-ext-ctl`, чтобы адрес контроллера совпал с `rotation.controller`.

### 3. Пересобрать и засеять состояние

```sh
sudo nixos-rebuild switch --flake .#example
```

Профиль ядра и `config.json` модуль не пишет. Один раз выполните сеятель из
репозитория (он создаёт только отсутствующие файлы):

```sh
sh /path/to/providermux/scripts/seed-egress.sh \
  --config-dir ~/.config/providermux \
  --bin-dir /run/current-system/sw/bin
```

Сеятель кладёт:

- `config.json` — `transport: proxy`, `rotation` на `127.0.0.1:9091`/`egress`,
  `egress_refresh` с абсолютным путём к `proxprobe` и интервалом `24h`;
- `egress/config.yaml` — пустой профиль с группой `egress` и `DIRECT`, чтобы
  ядро стартовало до первой сборки;
- `subscriptions.json` — пустое хранилище с `dedupe: none`.

### 4. Запустить и добавить подписки

```sh
systemctl --user start mihomo-egress.service providermux.service
```

Дальше — панель `http://127.0.0.1:8787/`: добавьте подписки. Пока список пуст,
шлюз работает через `DIRECT`. Метод проверки (`tcp`, `http`, `none`) выбирается
в форме «Проверка узлов». Это один выбор для двух путей: его пишет панель в
`egress_refresh.check`, им же пользуются кнопки «пинг» и «Проверить все».
Кнопки не меряют через контроллер: шлюз вызывает `proxprobe check` над
`build.json` последней сборки и кладёт вердикты в тот же ledger, из которого
таблица берёт задержку и состояние. Поэтому число в строке и число в отчёте
сборки — одно и то же; при `none` кнопки отвечают, что проверка выключена.

### 5. Первая сборка — вручную

Демон ждёт полный интервал перед первым прогоном, поэтому сразу после установки
узлов ещё нет. Запустите сборку один раз:

```sh
curl -s -X POST http://127.0.0.1:8787/_control/exit/refresh
```

Дождитесь `"running": false` в `GET /_control/exit`; дальше обновления идут по
`egress_refresh.interval`.

### 6. Проверка

```sh
sh /path/to/providermux/scripts/smoke-egress.sh
```

## Другие дистрибутивы

Один вход — `install-stack.sh`. Он не пишет в `/usr` и `/etc`, работает в
пользовательском профиле и на NixOS по умолчанию отказывается (`--force` — если
нужен именно пользовательский вариант).

```sh
./install-stack.sh                 # собрать, установить в ~/.local, запустить
./install-stack.sh --no-start      # установить, запуск вручную
./install-stack.sh --uninstall     # остановить и удалить своё
./install-stack.sh --uninstall --purge   # вместе с config.json и подписками
```

Этапы:

1. **Зависимости.** `curl`, `gzip`, `systemctl`; `go` — если не `--no-build`.
2. **Исходники.** Текущий репозиторий; `../proxprobe` рядом или клон в
   `~/.cache/providermux-stack`.
3. **Сборка.** Оба бинаря, `CGO_ENABLED=0`, версия из `git rev-parse`.
4. **Ядро.** Скачивание `mihomo-linux-<arch>-<version>.gz` из релизов
   MetaCubeX; архитектуры `amd64`, `arm64`, `386`.
5. **Состояние.** `scripts/seed-egress.sh`; существующие файлы не трогаются.
6. **Юниты.** `~/.config/systemd/user/{mihomo-egress,providermux}.service`;
   чужой юнит с тем же именем сохраняется в `.bak`.
7. **Запуск.** Сначала ядро, ожидание `:9091/version`, затем шлюз, ожидание
   `:8787/v1/models`.
8. **Первая сборка.** Только если в подписках есть записи; ожидание до 300 с.
9. **Проверка.** `scripts/smoke-egress.sh`.

Флаги: `--prefix`, `--bin-dir`, `--config-dir`, `--core-version`, `--token`,
`--providermux-src`, `--proxprobe-src`, `--no-build`, `--no-units`,
`--no-start`, `--no-refresh`, `--force`.

Автозапуск до входа в систему:

```sh
loginctl enable-linger "$USER"
```

## Проверка

`smoke-egress.sh` задаёт по вопросу каждой стороне:

- контроллер отвечает и в группе `egress` есть список узлов;
- `/v1/models` шлюза отвечает `200` (в server-режиме — с токеном);
- `/_control/exit` называет ту же группу, не содержит ошибки и не идёт сборка;
- `/_control/status` отвечает `200`.

Полный ответ — четыре строки `ok` и `smoke: ok (4 checks)`.

## Диагностика

### В панели меньше узлов, чем в подписке

Панель показывает **живые** узлы, а не разобранные. Замер 2026-12-07: две
подписки с `dedupe: none` разобрались в 199 узлов, после HTTP-проверки в профиль
попали 24 + `DIRECT`; на телефоне те же подписки выглядят как 60 и ~140,
потому что клиент показывает весь список, включая мёртвые.

Порядок разбора:

1. `report.txt` рядом с профилем: `nodes parsed=… alive=… written=…`. Если
   `written 0`, профиль не перезаписан — в панели останется прошлый список.
   Это и есть «25 серверов» при свежих 199: старый `config.yaml`.
2. `dedupe` не при чём, когда режим `none`: он не схлопывает ничего. `strict`
   схлопывает агрессивнее — это объясняет расхождения в другую сторону.
3. Проверка идёт через ядро и на машине с TUN-клиентом может ловить
   `HTTP 504` на всех узлах. В отчёте это строка `host-tun yes`.
4. Хотите увидеть разобранный список без проверки — `proxprobe build` и
   `build.json` в `--state-dir`; там же `parsed` и `unique`.

По умолчанию проверка — `tcp`: она оставляет узел в списке, если он принимает
соединение, и не отбрасывает его за то, что он не отдал пробный URL. `http`
строже — только узлы, через которые реально проходит запрос; `none` оставляет
и мёртвые узлы, и живость тогда проверяет только ротация
(`rotation.probe_count`). Если в отчёте `alive` резко меньше `parsed`, сверьте
`egress_refresh.check`: режим `http` и есть первая причина; переключите его на
`tcp` в панели и пересоберите список.

### Шлюз не видит proxprobe

Поиска нет: `exec` получает ровно `egress_refresh.command`. Если это имя без
`/`, оно ищется в `PATH` демона, а не вашей оболочки. Поставьте абсолютный путь
(`command -v proxprobe`) и перезапустите шлюз. Ошибка первого прогона —
`proxprobe: <verdict>` в журнале, с хвостом вывода сборщика.

### Сборка не началась

`refresher` ждёт интервал перед первым запуском. Запустите вручную
`POST /_control/exit/refresh`; проверьте `egress_refresh.enable`, `out`,
`subscriptions`, `interval > 0` и настроенную ротацию — без неё конфиг не
проходит загрузку.

### Ядро не стартует

Юнит `mihomo-egress` условен по `<egress.dir>/config.yaml`. Нет файла — нет
юнита: выполните сеятель. Проверьте профиль вручную: `mihomo -t -d DIR`.

### `egress rotation is not configured`

В `config.json` нет `rotation.controller` или `rotation.group`. Нужны оба;
адрес — `http(s)`, `probe_count >= 1`, `probe_url` не пуст.

### Контроллер отвечает `401`

Ядро закрыто секретом. Либо откройте `external-controller` без секрета на
loopback, либо передайте тот же секрет шлюзу.

## Обновление

- NixOS: поднять пин пакета (`tools/pkgs-bump providermux --rev <sha>`), затем
  `nixos-rebuild switch`. Ядро и proxprobe обновляются своими пинами.
- Остальные: перезапустить `install-stack.sh`; состояние и подписки
  сохраняются, юниты перезаписываются.

## Удаление

`install-stack.sh --uninstall` останавливает и удаляет юниты и бинари, которых
нет в `/nix/store`, состояние оставляет. `--purge` удаляет и каталог
`~/.config/providermux`.
