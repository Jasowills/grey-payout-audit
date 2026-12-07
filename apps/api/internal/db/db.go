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

func MigrateAndSeed(db *sql.DB) {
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
		from_currency VARCHAR(3) NOT NULL,
		to_currency VARCHAR(3) NOT NULL,
		rate DOUBLE PRECISION NOT NULL,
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
		created_at TIMESTAMPTZ DEFAULT NOW()
	);`

	if _, err := db.Exec(schema); err != nil {
		log.Fatalf("migration failed: %v", err)
	}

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
