# Argon v6 в CEP для Android и macOS

Этап 4 плана SYNC-D554, задачи SYNC-717 (Android), SYNC-716 (macOS); восстановление сеанса — часть SYNC-698/696.

## Общая часть (`cep/argon4/v6`)

- `DevicePlatform` — интерфейс ОС: `PublicKey`, `SignDigest` (DER ECDSA P-256 над готовым SHA-256), `LoadState`/`SaveState`. Закрытый ключ остаётся в ОС, Go получает только подписи и проверяет каждую до отправки (`signDeviceDigest`).
- `PlatformState` = публичный bundle + сертификат клиента. Сохраняется атомарно целиком.
- `NewEnrollment` — подписанный аппаратным ключом запрос: ID, узел, хеш корня, публичный ключ, время. ID выводится из публичного ключа (`EnrollmentID`), поэтому устройство не может занять чужой ID и повлиять на чужие продления и отзыв.
- `IssueEnrollment` (`cep-ca -action enroll-client -request …`) — выпуск оператором. Запрос — не разрешение: его надо передать оператору, который запускает выпуск. Проверяются подпись, ID, узел, корень, окно времени (−7 дней/+30 с, устаревший запрос отклоняется с просьбой создать новый) и CRL. Журнал `enrollments/` делает повтор идемпотентным. Срок — 30 дней, не дольше промежуточного CA.
- `ImportPlatformState` (и `NewEnrollment`) проверяют параметры оболочки bundle так же, как Linux `InstallBundle`; закрепляет корень, узел и роли, не даёт откатить CRL, срок узла и сертификата, требует совпадения ключа. Копия профиля без исходного аппаратного ключа не импортируется и не проходит handshake.
- `PlatformClient` — reconnect с backoff/jitter из этапа 1 (сбой IPC брокера или Keystore повторяется, отсутствующее или повреждённое состояние и неверный ключ — нет), повторное чтение состояния перед каждым handshake, продление внутри сеанса (`ClientRenewal`) с сохранением через `ImportPlatformState`. `NetworkChanged()` закрывает только TCP, туннель остаётся.

Ограничения v6 те же, что в Linux: TCP, IPv4, только последний узел цепочки, без обёртки Argon4, с `blockIPv6`.

## Android

- `Argon6DeviceKeys` — ключ `cep.argon6.<profile UUID>` в AndroidKeyStore: StrongBox, если есть `android.hardware.strongbox_keystore`, иначе TEE. Перед каждой операцией проверяется, что ключ аппаратный и неизвлекаемый. Программного fallback нет.
- Состояние — `noBackupFilesDir/argon6-<UUID>.json` (AtomicFile, 0600), в резервную копию не попадает.
- Движок: endpoint `argon6` в sing-box (`android/cep-engine/argon6_endpoint.go`), `cepcore.StartWithKeys`. Смена сети из `UpdateDefaultInterface` вызывает `NetworkChanged`. Пока сеанса нет, пакеты не уходят (kill switch).
- Регистрация в редакторе профиля: выбрать bundle → сохранить публичный запрос → импортировать ответ CA.

## macOS

- `Argon6Keys` — ключ Secure Enclave на профиль через CryptoKit. В Keychain (generic password `local.cep.argon6.key`, `AfterFirstUnlockThisDeviceOnly`) лежит только SE-обёртка ключа: она работает лишь в Secure Enclave этого Mac. Постоянный SecKey в Keychain недоступен: CEP подписан ad-hoc, а это требует entitlement (`-34018`, проверено). Состояние — `local.cep.argon6.state`.
- `Argon6Broker` — Unix-сокет 0600 `v6/argon6.sock` в каталоге приложения. Путь постоянный: работающий `argon6-platform` находит брокер и после перезапуска CEP, сокет прежнего запуска удаляется. Если помощник не найден в сборке, брокер отвечает об этом ошибкой. Отвечает только процессу, чей исполняемый файл (`LOCAL_PEERPID` + `proc_pidpath`) — найденный CEP `argon6-platform`; остальным соединение закрывается без ответа.
- `argon6-platform` (Contents/Helpers) — root-помощник: utun MTU 1200, ifconfig, ready-файл для cep-engine; при смене default route (опрос раз в секунду) и после сна — новый handshake. `-action request|import` — регистрация из UI.

## Регистрация

```sh
# оператор CA
cep-ca -state /var/lib/argon6-pki -action publish-trust -publish ./public
# устройство: «Создать публичный запрос по bundle» → argon6-request.json (0600)
cep-ca -state /var/lib/argon6-pki -action enroll-client -request argon6-request.json -output answer.json
# устройство: «Импортировать ответ CA»
```

Отозванный ID повторно не выпускается: для нового доступа нужен новый профиль (новый ключ).

## Проверки

- `go test -race ./v6` — регистрация, идемпотентность, чужой ID, подмена доверия, копия профиля без ключа, отзыв, неверная подпись платформы.
- `swift test --filter Argon6BrokerTests` — отказ чужому процессу, права сокета.
- `ARGON6_SE_E2E=<каталог с argon6-platform и cep-ca> swift test --filter Argon6SecureEnclaveTests` — настоящий Secure Enclave: запрос → enroll-client на временной PKI → import; ответ не принимается другим ключом. Пройдено на Apple silicon 05.12.2026.
- Android: `go test` движка с тегами `build.sh`, `:app:compileDebugKotlin`, `:app:testDebugUnitTest`.

Не проверено на устройствах: StrongBox на физическом Android, handshake/продление/смена сети/сон через настоящий шлюз, обновление приложения, расход батареи. Эти проверки входят в приёмку этапа 4.
