-- v15 (compatible with v3+): Add tables for pending scheduled messages and orphan reveal keys
CREATE TABLE whatsapp_pending_scheduled_message (
    bridge_id          TEXT    NOT NULL,
    user_login_id      TEXT    NOT NULL,
    reveal_key_id      TEXT    NOT NULL,
    chat_jid           TEXT    NOT NULL,
    sender_jid         TEXT    NOT NULL,
    message_id         TEXT    NOT NULL,
    is_from_me         BOOLEAN NOT NULL,
    scheduled_ts       BIGINT  NOT NULL,
    reveal_key         bytea,
    payload            bytea   NOT NULL,
    enc_iv             bytea,
    outer_context_info bytea,
    info_json          bytea   NOT NULL,
    created_at         BIGINT  NOT NULL,

    PRIMARY KEY (bridge_id, user_login_id, chat_jid, message_id),
    CONSTRAINT whatsapp_pending_scheduled_message_user_login_fkey FOREIGN KEY (bridge_id, user_login_id)
        REFERENCES user_login (bridge_id, id) ON UPDATE CASCADE ON DELETE CASCADE
);
CREATE INDEX whatsapp_pending_scheduled_message_rkid_idx ON whatsapp_pending_scheduled_message (bridge_id, user_login_id, reveal_key_id);
CREATE INDEX whatsapp_pending_scheduled_message_created_idx ON whatsapp_pending_scheduled_message (bridge_id, user_login_id, created_at);

CREATE TABLE whatsapp_scheduled_reveal_key (
    bridge_id     TEXT    NOT NULL,
    user_login_id TEXT    NOT NULL,
    reveal_key_id TEXT    NOT NULL,
    kind          TEXT    NOT NULL,
    chat_jid      TEXT    NOT NULL,
    sender_jid    TEXT    NOT NULL,
    is_from_me    BOOLEAN NOT NULL DEFAULT false,
    reveal_key    bytea,
    status        TEXT    NOT NULL,
    scheduled_ts  BIGINT  NOT NULL,
    created_at    BIGINT  NOT NULL,

    PRIMARY KEY (bridge_id, user_login_id, reveal_key_id, kind),
    CONSTRAINT whatsapp_scheduled_reveal_key_user_login_fkey FOREIGN KEY (bridge_id, user_login_id)
        REFERENCES user_login (bridge_id, id) ON UPDATE CASCADE ON DELETE CASCADE
);
CREATE INDEX whatsapp_scheduled_reveal_key_created_idx ON whatsapp_scheduled_reveal_key (bridge_id, user_login_id, created_at);
