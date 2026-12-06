# providermux на adminvps

Серверный режим нужен, чтобы трафик провайдеров шёл с адреса VPS, а не с
ноутбука. Клиент — плагин `providermux-dsh` в DSH — обращается к шлюзу по URL и
предъявляет токен.

## Что должно быть на VPS

- статический бинарь `providermux` (сборка с `CGO_ENABLED=0`);
- `proxprobe`, если список выходов собирается из подписок;
- `mihomo` с отдельным контроллером (на adminvps — `127.0.0.1:19091`),
  mixed-port на `127.0.0.1:7891` и профилем, который пишет `proxprobe`.
  Порт `9091` на adminvps занят Authelia, поэтому контроллер вынесен;
- подписки в `~/.config/providermux/subscriptions.json` (права `0600`).

Порт 9091 и 7891 не открываются наружу: их использует только демон.

## Конфигурация

`~/.config/providermux/config.json`:

```json
{
  "mode": "server",
  "listen": "127.0.0.1:8787",
  "public_url": "https://pmux.kyomufs.ru",
  "transport": "proxy",
  "transport_settings": {
    "url": "http://127.0.0.1:7891"
  },
  "retry": { "attempts": 4, "delay": "500ms" },
  "rotation": {
    "controller": "http://127.0.0.1:19091",
    "group": "egress",
    "transport": "proxy",
    "probe_count": 6,
    "ping": "http-get",
    "ping_proxy": "http://127.0.0.1:17891",
    "ping_timeout": "4s"
  },
  "egress_refresh": {
    "enable": true,
    "interval": "24h",
    "subscriptions": "~/.config/providermux/subscriptions.json",
    "out": "~/.config/providermux/egress",
    "command": "proxprobe",
    "check": "http"
  }
}
```

`public_url` — то, что увидит оператор в панели и вставит в плагин. Если за
VPS стоит reverse proxy с TLS, это его внешний адрес; сам демон TLS не делает.
Токен не пишется в `config.json`: он лежит в `~/.config/providermux/env`
(`PROVIDERMUX_TOKEN=...`, права `0600`) и подхватывается systemd-юнитом.
Без токена серверный режим не стартует.

`ping` принимает `tcp`, `http-get`, `http-post`. HTTP-режимы идут через
отдельный listener `probe` (`127.0.0.1:17891`), который создаёт `proxprobe`;
рабочий селектор `egress` при проверке не переключается. `tcp` на VPS без TUN
допустим, но проверяет только доступность порта, а не прохождение трафика.

## systemd

На adminvps юнит пишет NixOS-модуль `modules/services/providermux.nix`, это
user-юнит пользователя `kyomufs` с `linger=true`. Он запускает
`~/.local/bin/providermux up` через drop-in и читает `envFile`. Пример
самостоятельного unit-файла (не для adminvps):

```ini
[Unit]
Description=providermux gateway
After=network-online.target mihomo.service
Wants=network-online.target

[Service]
User=providermux
ExecStart=/usr/local/bin/providermux up
Restart=on-failure
RestartSec=3
NoNewPrivileges=true
PrivateTmp=true
ProtectSystem=strict
ProtectHome=read-only
ReadWritePaths=/home/providermux/.local/state/providermux

[Install]
WantedBy=multi-user.target
```

Под `ProtectHome=read-only` каталог состояния надо разрешить явно
(`ReadWritePaths`), иначе счётчики и журнал не пишутся.

```sh
systemctl daemon-reload
systemctl enable --now providermux
journalctl -u providermux -f
```

## Режим ротации

`rotation.mode` задаёт, что шлюз делает с отказом бесплатного канала:

- `proxy` (по умолчанию) — помечает текущий узел сгоревшим, переходит на
  следующий живой и повторяет запрос, пока серверы не закончатся. Счётчик
  переходов не зависит от `retry.attempts`: клиент не обязан повторять запрос,
  чтобы шлюз нашёл рабочий выход.
- `direct` — оставляет выбранный узел и передаёт отказ клиенту дословно.

Режим меняется в панели, вкладка «Сеть» → «Настройки», или запросом
`PUT /_control/exit/mode` с телом `{"mode":"proxy"}`. Значение сохраняется в
`config.json` и переживает перезапуск.

## Firewall и reverse proxy

Открыт только порт шлюза. Если TLS терминирует nginx/Caddy, слушать демону
лучше `127.0.0.1:8787`, а `public_url` указать внешний HTTPS-адрес.

```sh
ufw allow 443/tcp
ufw deny 8787/tcp
# на adminvps внешний TLS держит Caddy на 8444 за aeza-релеем,
# а прямой 8787 закрыт firewall
```

## Проверка

```sh
curl -s -o /dev/null -w '%{http_code}\n' \
  -H "Authorization: Bearer $PROVIDERMUX_TOKEN" https://pmux.kyomufs.ru/v1/models   # 200
curl -s -H "Authorization: Bearer $PROVIDERMUX_TOKEN" https://pmux.kyomufs.ru/_control/status
curl -s -H "Authorization: Bearer $PROVIDERMUX_TOKEN" https://pmux.kyomufs.ru/_control/exit
curl -s -o /dev/null -w '%{http_code}\n' https://pmux.kyomufs.ru/             # 200, панель
curl -s -o /dev/null -w '%{http_code}\n' https://pmux.kyomufs.ru/v1/models    # 401 без токена
```

В панели на вкладке «Сеть» видно упорядоченный список, состояние каждого узла и
кнопки «выбрать / пинг / сжечь». Сгоревшие узлы остаются в таблице, пока их не
сбросят: это позволяет видеть, что именно закончилось, а не терять историю.

## Плагин DSH

В DSH открой **Plugins → providermux-dsh**. На странице плагина есть секция
**Gateway** с полями:

- `Base URL` — `https://pmux.kyomufs.ru`;
- `Token` — тот же токен, что в конфиге демона.

Нажми **Save**: хост проверит URL, запишет профиль и переподключит плагин без
перезапуска DSH. Плагин ходит на `/v1/models` и `/v1/chat/completions`, значения
читаются при каждом запросе.

## Обновление списка выходов

`egress_refresh` сам запускает `proxprobe`, загружает новый профиль в mihomo и
выбирает первый живой узел, не помеченный сгоревшим. На adminvps это происходит
раз в 24 часа; ручной запуск — `POST /_control/exit/refresh`. Внешний таймер поверх
этого не нужен: второй владелец перезапустит ядро и оборвёт туннели.
