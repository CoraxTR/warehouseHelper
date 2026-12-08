-- Модуль «Уведомления» (раздел «Внутренние задачи» → «Уведомления»):
-- сообщения по расписанию в чаты склада и в личку сотруднику. Владелец записи
-- обоих таблиц — internal/notifications.

DROP TABLE IF EXISTS notification_targets;
DROP TABLE IF EXISTS notifications;

-- Уведомление: текст и правило расписания. Правило — три вида:
--   daily   — каждый день в at_time (days не используется);
--   monthly — в дни месяца из days (1..31), в коротких месяцах день сдвигается
--             на последний день месяца (31 февраля = 28/29);
--   weekly  — в дни недели из days (1 = Пн ... 7 = Вс);
--   once    — один раз: run_date + at_time, после этой даты не отправляется.
-- scope=shared — общее уведомление склада (owner_chat_id = 0), ставится на
-- странице хелпера; scope=personal — личное, владелец — chat_id лички бота.
-- days — список чисел через запятую: массивов не держим, чтобы парсинг жил в
-- одном месте (репозиторий) и не зависел от pgx-кодеков.
CREATE TABLE notifications (
    id            BIGSERIAL PRIMARY KEY,
    scope         TEXT NOT NULL CHECK (scope IN ('shared', 'personal')),
    owner_chat_id BIGINT NOT NULL DEFAULT 0,
    owner_name    TEXT NOT NULL DEFAULT '',
    text          TEXT NOT NULL,
    kind          TEXT NOT NULL CHECK (kind IN ('daily', 'monthly', 'weekly', 'once')),
    at_time       TEXT NOT NULL CHECK (at_time ~ '^([01][0-9]|2[0-3]):[0-5][0-9]$'),
    days          TEXT NOT NULL DEFAULT '',
    -- run_date — дата разового уведомления (kind = 'once'); у остальных NULL.
    run_date      DATE,
    created_at    TIMESTAMPTZ NOT NULL DEFAULT now(),
    CONSTRAINT notifications_personal_owner CHECK (scope <> 'personal' OR owner_chat_id <> 0)
);

-- Получатели: на строку на чат. last_sent_at — момент последней доставки в
-- этот чат: по нему тик понимает, что сегодняшний слот уже отработан, и не
-- шлёт повторно после рестарта. Маркер отдельный на каждый чат: если Telegram
-- принял сообщение в склад, а в общий чат отказал, повтор уйдёт только туда,
-- где доставки не было.
CREATE TABLE notification_targets (
    id              BIGSERIAL PRIMARY KEY,
    notification_id BIGINT NOT NULL REFERENCES notifications(id) ON DELETE CASCADE,
    chat_key        TEXT NOT NULL CHECK (chat_key IN ('warehouse', 'common', 'dm')),
    last_sent_at    TIMESTAMPTZ NOT NULL DEFAULT now(),
    CONSTRAINT notification_targets_chat_uniq UNIQUE (notification_id, chat_key)
);

-- Список общих уведомлений страницы и список «моих» в боте.
CREATE INDEX notifications_scope_owner_idx ON notifications (scope, owner_chat_id);
