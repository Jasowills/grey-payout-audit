package db

import (
	"database/sql"
	"log"
	"os"

	_ "github.com/lib/pq"
)

func Connect() *sql.DB {
	dsn := os.Getenv("DATABASE_URL")
	if dsn == "" {
		dsn = "postgres://grey@localhost:5432/grey_payouts?sslmode=disable"
	}

	conn, err := sql.Open("postgres", dsn)
	if err != nil {
		log.Fatalf("failed to open db: %v", err)
	}

	conn.SetMaxOpenConns(10)
	conn.SetMaxIdleConns(5)

	if err := conn.Ping(); err != nil {
		log.Fatalf("failed to ping db: %v", err)
	}

	return conn
}

func Migrate(db *sql.DB) {
	schema := `
	CREATE TABLE IF NOT EXISTS users (
		id UUID PRIMARY KEY,
		email TEXT UNIQUE NOT NULL,
		full_name TEXT NOT NULL
	);

	CREATE TABLE IF NOT EXISTS wallets (
		id UUID PRIMARY KEY,
		user_id UUID NOT NULL REFERENCES users(id),
		currency VARCHAR(3) NOT NULL,
		balance DOUBLE PRECISION NOT NULL
	);

	CREATE TABLE IF NOT EXISTS recipients (
		id UUID PRIMARY KEY,
		user_id UUID NOT NULL REFERENCES users(id),
		bank_name TEXT NOT NULL,
		account_number TEXT NOT NULL,
		currency VARCHAR(3) NOT NULL
	);

	CREATE TABLE IF NOT EXISTS fx_quotes (
		id UUID PRIMARY KEY,
		user_id UUID REFERENCES users(id),
		from_currency VARCHAR(3) NOT NULL,
		to_currency VARCHAR(3) NOT NULL,
		rate DOUBLE PRECISION NOT NULL,
		amount DOUBLE PRECISION,
		fee DOUBLE PRECISION,
		payout_amount DOUBLE PRECISION,
		consumed_at TIMESTAMPTZ,
		expires_at TIMESTAMPTZ NOT NULL
	);

	CREATE TABLE IF NOT EXISTS transfers (
		id UUID PRIMARY KEY,
		user_id UUID NOT NULL REFERENCES users(id),
		wallet_id UUID NOT NULL REFERENCES wallets(id),
		recipient_id UUID NOT NULL REFERENCES recipients(id),
		amount DOUBLE PRECISION NOT NULL,
		fee DOUBLE PRECISION NOT NULL,
		exchange_rate DOUBLE PRECISION NOT NULL,
		payout_amount DOUBLE PRECISION NOT NULL,
		status VARCHAR(32) NOT NULL,
		provider_ref TEXT,
		idempotency_key TEXT,
		request_hash TEXT,
		provider_status TEXT,
		dispatch_owner TEXT,
		dispatch_lease_expires_at TIMESTAMPTZ,
		created_at TIMESTAMPTZ DEFAULT NOW()
	);`

	if _, err := db.Exec(schema); err != nil {
		log.Fatalf("migration failed: %v", err)
	}

	// Idempotency columns/index for databases created before they existed
	// (CREATE TABLE IF NOT EXISTS above is a no-op for those). Columns stay
	// nullable for legacy rows; the service always writes them for new rows.
	idempotencyMigration := `
	ALTER TABLE transfers ADD COLUMN IF NOT EXISTS idempotency_key TEXT;
	ALTER TABLE transfers ADD COLUMN IF NOT EXISTS request_hash TEXT;
	ALTER TABLE transfers ADD COLUMN IF NOT EXISTS provider_status TEXT;
	ALTER TABLE transfers ADD COLUMN IF NOT EXISTS dispatch_owner TEXT;
	ALTER TABLE transfers ADD COLUMN IF NOT EXISTS dispatch_lease_expires_at TIMESTAMPTZ;
	ALTER TABLE fx_quotes ADD COLUMN IF NOT EXISTS user_id UUID REFERENCES users(id);
	ALTER TABLE fx_quotes ADD COLUMN IF NOT EXISTS amount DOUBLE PRECISION;
	ALTER TABLE fx_quotes ADD COLUMN IF NOT EXISTS fee DOUBLE PRECISION;
	ALTER TABLE fx_quotes ADD COLUMN IF NOT EXISTS payout_amount DOUBLE PRECISION;
	ALTER TABLE fx_quotes ADD COLUMN IF NOT EXISTS consumed_at TIMESTAMPTZ;
	CREATE UNIQUE INDEX IF NOT EXISTS transfers_user_idempotency_key_uidx
		ON transfers(user_id, idempotency_key);
	CREATE INDEX IF NOT EXISTS transfers_dispatch_lease_idx
		ON transfers(status, dispatch_lease_expires_at);`
	if _, err := db.Exec(idempotencyMigration); err != nil {
		log.Fatalf("idempotency migration failed: %v", err)
	}
}

// SeedDemo inserts well-known local-development accounts. It must never run
// in production: the seeded users have predictable IDs and funded wallets.
func SeedDemo(db *sql.DB) {
	seed := `
	INSERT INTO users (id, email, full_name) VALUES
		('11111111-1111-1111-1111-111111111111', 'ada@grey.co', 'Ada Okafor'),
		('22222222-2222-2222-2222-222222222222', 'tunde@grey.co', 'Tunde Bakare')
	ON CONFLICT (id) DO NOTHING;

	INSERT INTO wallets (id, user_id, currency, balance) VALUES
		('aaaa1111-1111-1111-1111-111111111111', '11111111-1111-1111-1111-111111111111', 'USD', 1000.00),
		('bbbb2222-2222-2222-2222-222222222222', '22222222-2222-2222-2222-222222222222', 'USD', 5000.00)
	ON CONFLICT (id) DO NOTHING;

	INSERT INTO recipients (id, user_id, bank_name, account_number, currency) VALUES
		('cccc1111-1111-1111-1111-111111111111', '11111111-1111-1111-1111-111111111111', 'GTBank Nigeria', '0123456789', 'NGN'),
		('cccc2222-2222-2222-2222-222222222222', '11111111-1111-1111-1111-111111111111', 'Equity Bank Kenya', '9876543210', 'KES')
	ON CONFLICT (id) DO NOTHING;`

	if _, err := db.Exec(seed); err != nil {
		log.Fatalf("seed failed: %v", err)
	}
}

// MigrateAndSeed is kept for local development and tests.
func MigrateAndSeed(db *sql.DB) {
	Migrate(db)
	SeedDemo(db)
}
