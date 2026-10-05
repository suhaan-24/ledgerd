DROP TABLE IF EXISTS idempotency_keys;
DROP TABLE IF EXISTS ledger_entries;
DROP TABLE IF EXISTS transfers;
DROP FUNCTION IF EXISTS ledger_check_transfer_balanced();
DROP FUNCTION IF EXISTS ledger_forbid_mutation();
