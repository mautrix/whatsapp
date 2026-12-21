-- v14 (compatible with v3+): Mark legacy bridge fake message IDs as fake
UPDATE message SET id='fake:' || id WHERE id LIKE '%:FAKE::%' AND id NOT LIKE 'fake:%';
UPDATE message SET reply_to_id='fake:' || reply_to_id WHERE reply_to_id LIKE '%:FAKE::%' AND reply_to_id NOT LIKE 'fake:%';
UPDATE message SET thread_root_id='fake:' || thread_root_id WHERE thread_root_id LIKE '%:FAKE::%' AND thread_root_id NOT LIKE 'fake:%';
