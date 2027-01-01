-- A signed upload runs with every claim of its signer's token, which policies read through
-- baseveo.jwt(), baseveo.aal() and baseveo.is_anonymous(). Nobody knows the claims of the tokens
-- already there, and they only last 2 hours: their holders sign again.
DELETE FROM storage.upload_tokens;
ALTER TABLE storage.upload_tokens ADD COLUMN claims text NOT NULL;
