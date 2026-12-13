-- v13 (compatible with v3+): Store the chat JID history sync used for each conversation
ALTER TABLE whatsapp_history_sync_conversation ADD COLUMN history_chat_jid TEXT;
