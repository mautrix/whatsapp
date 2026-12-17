-- v14 (compatible with v3+): Mark legacy bridge fake message IDs as fake
UPDATE message SET id='fake:' || id WHERE id LIKE '%:FAKE::%' AND id NOT LIKE 'fake:%';
