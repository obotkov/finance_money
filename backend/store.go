package main

import (
	"context"
	"embed"
	"errors"
	"fmt"
	"log/slog"
	"math"
	"strings"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"
)

//go:embed migrations/*.sql
var migrations embed.FS

// transferCategory is what the page shows in the category column of a transfer.
const transferCategory = "Перевод"

// tradeCategory стоит в колонке категории у покупки и продажи монеты.
const tradeCategory = "Сделка"

// cryptoKind — тип счёта, на котором можно держать монеты и записывать сделки.
const cryptoKind = "Криптокошелёк"

// maxCategoryDepth limits nesting to four levels (depth 0..3), as the page does.
const maxCategoryDepth = 3

// Валюта счёта: рубли, доллары, евро и любая монета — встроенная или своя
// (isCurrency в coins.go). Купленные монеты лежат на самом крипто-счёте
// сделками, отдельного счёта им не нужно.

// defaultCategories are copied to every new user.
var defaultCategories = []struct{ name, kind, icon string }{
	{"Продукты", "expense", "🛒"},
	{"Кафе и доставка", "expense", "🍕"},
	{"Транспорт", "expense", "🚗"},
	{"Жильё и связь", "expense", "🏠"},
	{"Здоровье", "expense", "💊"},
	{"Подписки", "expense", "📺"},
	{"Спорт", "expense", "🏋️"},
	{"Одежда", "expense", "👕"},
	{"Развлечения", "expense", "🎬"},
	{"Накопления", "expense", "🐷"},
	{"Зарплата", "income", "💰"},
	{"Подработка", "income", "💼"},
	{"Проценты по вкладу", "income", "📈"},
	{"Возврат", "income", "↩️"},
}

type Account struct {
	ID      int64   `json:"id"`
	Name    string  `json:"name"`
	Kind    string  `json:"kind"`
	Balance float64 `json:"balance"`
	Cur     string  `json:"cur"`
	// CreatedAt dates the opening-balance row of the export
	CreatedAt string `json:"createdAt"`
	// пулы ликвидности на крипто-счёте (pools.go)
	Pools []Pool `json:"pools,omitempty"`
}

type Category struct {
	ID     int64  `json:"id"`
	Name   string `json:"name"`
	Parent *int64 `json:"parent"`
	Kind   string `json:"kind"`
	Icon   string `json:"icon"`
}

// Tx is an operation in the shape the page works with: v is signed for income
// and expense; a transfer carries the credited amount in got/gotCur.
type Tx struct {
	ID     int64    `json:"id"`
	Date   string   `json:"d"`
	Time   string   `json:"tm,omitempty"` // 14:30 or 14:30:05, empty when unknown
	Title  string   `json:"t"`
	Cat    string   `json:"c"`
	Acc    string   `json:"a"`
	To     string   `json:"to,omitempty"`
	V      float64  `json:"v"`
	Got    *float64 `json:"got,omitempty"`
	GotCur string   `json:"gotCur,omitempty"`
	Type   string   `json:"type"`
	// закрытая покупка: цена продажи в валюте счёта и день закрытия
	Close     *float64 `json:"close,omitempty"`
	CloseDate string   `json:"closeD,omitempty"`
}

// CryptoPortfolio is a wallet or an exchange account with coins inside. The
// page counts its balance from the rates and its profit from Invested.
type CryptoPortfolio struct {
	ID     int64         `json:"id"`
	Name   string        `json:"name"`
	Place  string        `json:"place"`
	Assets []CryptoAsset `json:"assets"`
	// позиции в пулах ликвидности (pools.go)
	Pools []Pool `json:"pools"`
}

// CryptoAsset is one coin in a portfolio: how much of it there is and how much
// was put into it, in USDT.
type CryptoAsset struct {
	ID       int64   `json:"id"`
	Coin     string  `json:"coin"`
	Amount   float64 `json:"amount"`
	Invested float64 `json:"invested"`
}

type Rate struct {
	Rub       float64   `json:"rub"`
	Source    string    `json:"source"`
	UpdatedAt time.Time `json:"updatedAt"`
}

// State is everything the page renders for one user.
type State struct {
	User      *User             `json:"user,omitempty"`
	Accounts  []Account         `json:"accounts"`
	Cats      []Category        `json:"cats"`
	Txs       []Tx              `json:"txs"`
	Crypto    []CryptoPortfolio `json:"crypto"`
	Backups   []BackupInfo      `json:"backups"`
	Recurring []Recurring       `json:"recurring"`
	Budgets   []Budget          `json:"budgets"`
	// свои монеты пользователя сверх встроенного списка
	Coins []Coin `json:"coins"`
	// Telegram: настроен ли бот, подключён ли чат (handlers.go заполняет)
	Telegram TelegramState `json:"telegram"`
	// уведомления о бюджетах и пуши: ключ для подписки браузера, сколько устройств подписано
	BudgetAlert BudgetAlert `json:"budgetAlert"`
	// виджеты на Сводке (widgets.go); null — не настраивались
	Widgets []Widget `json:"widgets"`
	// passkeys для входа (passkeys.go)
	Passkeys []PasskeyInfo `json:"passkeys"`
	// ключи доступа для ИИ-ассистентов (mcp.go)
	APITokens   []APITokenInfo `json:"apiTokens"`
	PushKey     string         `json:"pushKey,omitempty"`
	PushDevices int            `json:"pushDevices"`
	// бекап, с которым данные сейчас совпадают; null — их меняли после сохранения
	CurrentBackup *int64          `json:"currentBackup"`
	Rates         map[string]Rate `json:"rates"`
	// курсы за последние дни для графиков: код → день (ГГГГ-ММ-ДД) → рубли
	History map[string]map[string]float64 `json:"history"`
}

// APIError is a user-facing error: its message is shown in the page as is.
type APIError struct {
	Status int
	Msg    string
}

func (e *APIError) Error() string { return e.Msg }

func badRequest(msg string) error { return &APIError{400, msg} }
func notFound(msg string) error   { return &APIError{404, msg} }

// Store keeps each user's data apart: every method that touches accounts,
// categories or operations takes the user id and filters by it.
type Store struct {
	db  *pgxpool.Pool
	log *slog.Logger
}

// OpenStore connects to Postgres, waiting for it to come up, and applies pending migrations.
func OpenStore(ctx context.Context, dsn string, log *slog.Logger) (*Store, error) {
	pool, err := pgxpool.New(ctx, dsn)
	if err != nil {
		return nil, fmt.Errorf("parse DATABASE_URL: %w", err)
	}
	for attempt := 1; ; attempt++ {
		if err = pool.Ping(ctx); err == nil {
			break
		}
		if attempt == 30 {
			pool.Close()
			return nil, fmt.Errorf("connect to database: %w", err)
		}
		log.Warn("waiting for database", "err", err)
		select {
		case <-ctx.Done():
			pool.Close()
			return nil, ctx.Err()
		case <-time.After(2 * time.Second):
		}
	}
	s := &Store{db: pool, log: log}
	if err := s.migrate(ctx); err != nil {
		pool.Close()
		return nil, err
	}
	return s, nil
}

func (s *Store) Close()                         { s.db.Close() }
func (s *Store) Ping(ctx context.Context) error { return s.db.Ping(ctx) }

func (s *Store) migrate(ctx context.Context) error {
	if _, err := s.db.Exec(ctx, `CREATE TABLE IF NOT EXISTS schema_migrations (
		name       TEXT PRIMARY KEY,
		applied_at TIMESTAMPTZ NOT NULL DEFAULT now()
	)`); err != nil {
		return err
	}
	entries, err := migrations.ReadDir("migrations")
	if err != nil {
		return err
	}
	for _, e := range entries {
		var done bool
		if err := s.db.QueryRow(ctx, `SELECT EXISTS (SELECT 1 FROM schema_migrations WHERE name = $1)`, e.Name()).Scan(&done); err != nil {
			return err
		}
		if done {
			continue
		}
		sql, err := migrations.ReadFile("migrations/" + e.Name())
		if err != nil {
			return err
		}
		err = pgx.BeginFunc(ctx, s.db, func(tx pgx.Tx) error {
			if _, err := tx.Exec(ctx, string(sql)); err != nil {
				return err
			}
			_, err := tx.Exec(ctx, `INSERT INTO schema_migrations (name) VALUES ($1)`, e.Name())
			return err
		})
		if err != nil {
			return fmt.Errorf("migration %s: %w", e.Name(), err)
		}
		s.log.Info("applied migration", "name", e.Name())
	}
	return nil
}

// State returns the user's data, newest operations first, and the shared rates.
func (s *Store) State(ctx context.Context, uid int64) (*State, error) {
	st := &State{Rates: map[string]Rate{}, History: map[string]map[string]float64{}}
	var err error

	rows, _ := s.db.Query(ctx, `
		SELECT id, name, kind, balance, currency, to_char(created_at, 'YYYY-MM-DD')
		FROM accounts WHERE user_id = $1 ORDER BY position, id`, uid)
	st.Accounts, err = pgx.CollectRows(rows, func(r pgx.CollectableRow) (Account, error) {
		var a Account
		err := r.Scan(&a.ID, &a.Name, &a.Kind, &a.Balance, &a.Cur, &a.CreatedAt)
		return a, err
	})
	if err != nil {
		return nil, err
	}
	_, accPools, err := s.poolsOf(ctx, uid)
	if err != nil {
		return nil, err
	}
	for i := range st.Accounts {
		st.Accounts[i].Pools = accPools[st.Accounts[i].ID]
	}

	rows, _ = s.db.Query(ctx, `SELECT id, name, parent_id, kind, icon FROM categories WHERE user_id = $1 ORDER BY position, id`, uid)
	st.Cats, err = pgx.CollectRows(rows, func(r pgx.CollectableRow) (Category, error) {
		var c Category
		err := r.Scan(&c.ID, &c.Name, &c.Parent, &c.Kind, &c.Icon)
		return c, err
	})
	if err != nil {
		return nil, err
	}

	rows, _ = s.db.Query(ctx, `
		SELECT t.id, to_char(t.date, 'YYYY-MM-DD'),
		       CASE WHEN t.time IS NULL THEN ''
		            WHEN right(t.time::text, 3) = ':00' THEN left(t.time::text, 5)
		            ELSE t.time::text END,
		       t.title, t.type, t.category_name,
		       a.name, COALESCE(b.name, ''), COALESCE(b.currency, ''), t.amount, t.received, t.coin,
		       t.close_price, COALESCE(to_char(t.close_date, 'YYYY-MM-DD'), '')
		FROM transactions t
		JOIN accounts a ON a.id = t.account_id
		LEFT JOIN accounts b ON b.id = t.to_account_id
		WHERE t.user_id = $1
		ORDER BY t.date DESC, t.time DESC NULLS LAST, t.id DESC`, uid)
	st.Txs, err = pgx.CollectRows(rows, func(r pgx.CollectableRow) (Tx, error) {
		var t Tx
		var received *float64
		var coin string
		err := r.Scan(&t.ID, &t.Date, &t.Time, &t.Title, &t.Type, &t.Cat, &t.Acc, &t.To, &t.GotCur, &t.V, &received, &coin, &t.Close, &t.CloseDate)
		switch t.Type {
		case "expense":
			t.V = -t.V
		case "transfer":
			t.Cat, t.Got = transferCategory, received
		case "buy", "sell":
			// v — что сделка сделала с остатком счёта, got/gotCur — сколько
			// монеты пришло (покупка) или ушло (продажа)
			t.Cat, t.Got, t.GotCur = tradeCategory, received, coin
			if t.Type == "buy" {
				t.V = -t.V
			}
		}
		return t, err
	})
	if err != nil {
		return nil, err
	}

	st.Crypto, err = s.cryptoPortfolios(ctx, uid)
	if err != nil {
		return nil, err
	}

	st.Recurring, err = s.recurring(ctx, uid)
	if err != nil {
		return nil, err
	}
	if st.Budgets, err = s.budgets(ctx, uid); err != nil {
		return nil, err
	}
	if st.Coins, err = s.userCoins(ctx, uid); err != nil {
		return nil, err
	}
	if st.Widgets, err = s.widgets(ctx, uid); err != nil {
		return nil, err
	}
	if st.Passkeys, err = s.Passkeys(ctx, uid); err != nil {
		return nil, err
	}
	if st.APITokens, err = s.APITokens(ctx, uid); err != nil {
		return nil, err
	}
	if st.BudgetAlert, err = s.budgetAlert(ctx, uid); err != nil {
		return nil, err
	}
	if st.PushDevices, err = s.pushDevices(ctx, uid); err != nil {
		return nil, err
	}

	st.Backups, err = s.Backups(ctx, uid)
	if err != nil {
		return nil, err
	}
	st.CurrentBackup, err = s.CurrentBackup(ctx, uid)
	if err != nil {
		return nil, err
	}

	rows, _ = s.db.Query(ctx, `SELECT code, rub, source, updated_at FROM rates`)
	defer rows.Close()
	for rows.Next() {
		var code string
		var r Rate
		if err := rows.Scan(&code, &r.Rub, &r.Source, &r.UpdatedAt); err != nil {
			return nil, err
		}
		st.Rates[code] = r
	}
	if err := rows.Err(); err != nil {
		return nil, err
	}

	rows, _ = s.db.Query(ctx, `
		SELECT code, to_char(day, 'YYYY-MM-DD'), rub FROM rate_history
		WHERE day >= CURRENT_DATE - $1::int ORDER BY code, day`, historyDays)
	defer rows.Close()
	for rows.Next() {
		var code, day string
		var rub float64
		if err := rows.Scan(&code, &day, &rub); err != nil {
			return nil, err
		}
		if st.History[code] == nil {
			st.History[code] = map[string]float64{}
		}
		st.History[code][day] = rub
	}
	return st, rows.Err()
}

// ---- accounts ----

type AccountInput struct {
	Name    string  `json:"name"`
	Kind    string  `json:"kind"`
	Balance float64 `json:"balance"`
	Cur     string  `json:"cur"`
}

func (in *AccountInput) validate() error {
	in.Name, in.Kind = strings.TrimSpace(in.Name), strings.TrimSpace(in.Kind)
	if in.Name == "" {
		return badRequest("Укажите название счёта")
	}
	if in.Kind == "" {
		in.Kind = "Карта"
	}
	if in.Cur == "" {
		in.Cur = "RUB"
	}
	if !isCurrency(in.Cur) {
		return badRequest("Неизвестная валюта " + in.Cur)
	}
	return nil
}

func (s *Store) CreateAccount(ctx context.Context, uid int64, in AccountInput) error {
	if err := in.validate(); err != nil {
		return err
	}
	_, err := s.db.Exec(ctx, `INSERT INTO accounts (user_id, name, kind, balance, currency) VALUES ($1, $2, $3, $4, $5)`,
		uid, in.Name, in.Kind, in.Balance, in.Cur)
	return err
}

// OrderAccounts задаёт порядок счетов: ids — все счета пользователя в нужном порядке.
func (s *Store) OrderAccounts(ctx context.Context, uid int64, in struct {
	IDs []int64 `json:"ids"`
}) error {
	return pgx.BeginFunc(ctx, s.db, func(tx pgx.Tx) error {
		var n int
		if err := tx.QueryRow(ctx, `SELECT count(*) FROM accounts WHERE user_id = $1`, uid).Scan(&n); err != nil {
			return err
		}
		seen := map[int64]bool{}
		for _, id := range in.IDs {
			seen[id] = true
		}
		if len(in.IDs) != n || len(seen) != n {
			return badRequest("Список счетов устарел — обновите страницу")
		}
		for i, id := range in.IDs {
			tag, err := tx.Exec(ctx, `UPDATE accounts SET position = $1 WHERE id = $2 AND user_id = $3`, i+1, id, uid)
			if err != nil {
				return err
			}
			if tag.RowsAffected() == 0 {
				return badRequest("Список счетов устарел — обновите страницу")
			}
		}
		return nil
	})
}

// UpdateAccount sets the balance directly, like the page's account dialog.
func (s *Store) UpdateAccount(ctx context.Context, uid, id int64, in AccountInput) error {
	if err := in.validate(); err != nil {
		return err
	}
	// у счёта с пулами нельзя сменить валюту или тип: события пулов меняли его остаток в этой валюте
	var pooled bool
	if err := s.db.QueryRow(ctx, `
		SELECT EXISTS (SELECT 1 FROM lp_positions p JOIN accounts a ON a.id = p.account_id
		               WHERE p.account_id = $1 AND a.user_id = $2 AND (a.currency <> $3 OR a.kind <> $4))`,
		id, uid, in.Cur, in.Kind).Scan(&pooled); err != nil {
		return err
	}
	if pooled {
		return badRequest("На счёте есть пулы ликвидности — валюту и тип счёта не поменять, пока они есть")
	}
	tag, err := s.db.Exec(ctx, `
		UPDATE accounts SET name = $3, kind = $4, balance = $5, currency = $6
		WHERE id = $1 AND user_id = $2`,
		id, uid, in.Name, in.Kind, in.Balance, in.Cur)
	if err == nil && tag.RowsAffected() == 0 {
		return notFound("Счёт не найден")
	}
	return err
}

// DeleteAccount removes the account. With replace > 0 its operations move to
// that account — the currency must be the same — and it takes over the deleted
// balance; transfers between the two would become transfers to themselves, so
// they go. Without a replacement the operations are deleted with the account.
// Either way the balances of the other accounts lose what the gone operations
// had added to them.
func (s *Store) DeleteAccount(ctx context.Context, uid, id, replace int64) error {
	return pgx.BeginFunc(ctx, s.db, func(tx pgx.Tx) error {
		var cur string
		err := tx.QueryRow(ctx, `SELECT currency FROM accounts WHERE id = $1 AND user_id = $2 FOR UPDATE`, id, uid).Scan(&cur)
		if errors.Is(err, pgx.ErrNoRows) {
			return notFound("Счёт не найден")
		}
		if err != nil {
			return err
		}
		var pooled bool
		if err := tx.QueryRow(ctx, `SELECT EXISTS (SELECT 1 FROM lp_positions WHERE account_id = $1)`, id).Scan(&pooled); err != nil {
			return err
		}
		if pooled {
			return badRequest("На счёте есть пулы ликвидности — сначала удалите их в разделе «Криптовалюта»")
		}
		if replace > 0 {
			if err := moveTxs(ctx, tx, uid, id, replace, cur); err != nil {
				return err
			}
			// повторяющиеся операции переезжают вместе с операциями
			if _, err := tx.Exec(ctx, `UPDATE recurring SET account_id = $3 WHERE account_id = $2 AND user_id = $1`, uid, id, replace); err != nil {
				return err
			}
		} else if err := undoTxs(ctx, tx, uid, id); err != nil {
			return err
		}
		tag, err := tx.Exec(ctx, `DELETE FROM accounts WHERE id = $1 AND user_id = $2`, id, uid)
		if err == nil && tag.RowsAffected() == 0 {
			return notFound("Счёт не найден")
		}
		return err
	})
}

// moveTxs hands the operations of one account over to another of the same currency.
func moveTxs(ctx context.Context, tx pgx.Tx, uid, id, replace int64, cur string) error {
	if replace == id {
		return badRequest("Перенести операции можно только на другой счёт")
	}
	var repCur string
	err := tx.QueryRow(ctx, `SELECT currency FROM accounts WHERE id = $1 AND user_id = $2 FOR UPDATE`, replace, uid).Scan(&repCur)
	if errors.Is(err, pgx.ErrNoRows) {
		return notFound("Счёт для переноса не найден")
	}
	if err != nil {
		return err
	}
	if repCur != cur {
		return badRequest("Операции можно перенести только на счёт в той же валюте")
	}

	rows, err := tx.Query(ctx, `
		SELECT id FROM transactions
		WHERE user_id = $1 AND ((account_id = $2 AND to_account_id = $3) OR (account_id = $3 AND to_account_id = $2))`,
		uid, id, replace)
	if err != nil {
		return err
	}
	selfTransfers, err := pgx.CollectRows(rows, pgx.RowTo[int64])
	if err != nil {
		return err
	}
	for _, txID := range selfTransfers {
		if err := removeTx(ctx, tx, uid, txID); err != nil {
			return err
		}
	}

	if _, err := tx.Exec(ctx, `UPDATE transactions SET account_id = $3 WHERE user_id = $1 AND account_id = $2`, uid, id, replace); err != nil {
		return err
	}
	if _, err := tx.Exec(ctx, `UPDATE transactions SET to_account_id = $3 WHERE user_id = $1 AND to_account_id = $2`, uid, id, replace); err != nil {
		return err
	}
	// вместе с операциями переезжает и остаток — в нём есть и начальный, которого нет в операциях
	var left float64
	if err := tx.QueryRow(ctx, `SELECT balance FROM accounts WHERE id = $1 AND user_id = $2`, id, uid).Scan(&left); err != nil {
		return err
	}
	return addBalance(ctx, tx, replace, left)
}

// undoTxs takes the operations of the account being deleted out of the balances
// of the accounts on the other side of them. The operations themselves go with
// the account, by the foreign key.
func undoTxs(ctx context.Context, tx pgx.Tx, uid, id int64) error {
	if _, err := tx.Exec(ctx, `
		UPDATE accounts a SET balance = a.balance - x.total
		FROM (SELECT to_account_id AS id, SUM(received) AS total FROM transactions
			WHERE user_id = $1 AND account_id = $2 AND to_account_id IS NOT NULL
			GROUP BY to_account_id) x
		WHERE a.id = x.id AND a.user_id = $1`, uid, id); err != nil {
		return err
	}
	_, err := tx.Exec(ctx, `
		UPDATE accounts a SET balance = a.balance + x.total
		FROM (SELECT account_id AS id, SUM(amount) AS total FROM transactions
			WHERE user_id = $1 AND to_account_id = $2
			GROUP BY account_id) x
		WHERE a.id = x.id AND a.user_id = $1`, uid, id)
	return err
}

// ---- operations ----

type TxInput struct {
	Date      string   `json:"date"`
	Time      string   `json:"time"` // optional: 14:30 or 14:30:05
	Title     string   `json:"title"`
	Type      string   `json:"type"`
	Category  string   `json:"category"`
	Account   string   `json:"account"`
	ToAccount string   `json:"toAccount"`
	Amount    float64  `json:"amount"`
	Received  *float64 `json:"received"`
	Coin      string   `json:"coin"` // покупка и продажа: какая монета
	// закрытие покупки: цена, по которой монета продана целиком, и когда
	Close     *float64 `json:"close"`
	CloseDate string   `json:"closeDate"`
}

func (in *TxInput) validate() error {
	in.Title, in.Category = strings.TrimSpace(in.Title), strings.TrimSpace(in.Category)
	if _, err := time.Parse(time.DateOnly, in.Date); err != nil {
		return badRequest("Дата должна быть в формате ГГГГ-ММ-ДД")
	}
	if in.Time != "" {
		clock, ok := parseClock(in.Time)
		if !ok {
			return badRequest("Время должно быть в формате ЧЧ:ММ или ЧЧ:ММ:СС")
		}
		in.Time = clock
	}
	if !(in.Amount > 0) {
		return badRequest("Сумма должна быть больше нуля")
	}
	if in.Account == "" {
		return badRequest("Выберите счёт")
	}
	switch in.Type {
	case "transfer":
		if in.ToAccount == "" || in.ToAccount == in.Account {
			return badRequest("Выберите разные счета")
		}
		if in.Title == "" {
			in.Title = transferCategory
		}
	case "buy", "sell":
		in.Coin = strings.ToUpper(strings.TrimSpace(in.Coin))
		if coinID(in.Coin) == "" {
			return badRequest("Неизвестная монета")
		}
		if in.Received == nil || !(*in.Received > 0) {
			return badRequest("Укажите количество монеты")
		}
		if in.ToAccount != "" {
			return badRequest("Сделка записывается на один счёт")
		}
		if in.Title == "" {
			in.Title = tradeCategory
		}
		if in.Close != nil {
			if in.Type != "buy" {
				return badRequest("Закрыть можно только покупку")
			}
			if !(*in.Close > 0) {
				return badRequest("Цена закрытия должна быть больше нуля")
			}
			if _, err := time.Parse(time.DateOnly, in.CloseDate); err != nil {
				return badRequest("Дата закрытия должна быть в формате ГГГГ-ММ-ДД")
			}
			if in.CloseDate < in.Date {
				return badRequest("Сделку нельзя закрыть раньше покупки")
			}
		}
	case "expense", "income":
		if in.Category == "" {
			return badRequest("Выберите категорию")
		}
		if in.Title == "" {
			in.Title = in.Category
		}
	default:
		return badRequest("Неизвестный тип операции")
	}
	return nil
}

func (s *Store) CreateTx(ctx context.Context, uid int64, in TxInput) error {
	if err := in.validate(); err != nil {
		return err
	}
	return pgx.BeginFunc(ctx, s.db, func(tx pgx.Tx) error { return insertTx(ctx, tx, uid, in, nil) })
}

// UpdateTx replaces an operation: the old one is rolled back from the balances
// and the new one recorded under the same id, so its place in the list holds.
func (s *Store) UpdateTx(ctx context.Context, uid, id int64, in TxInput) error {
	if err := in.validate(); err != nil {
		return err
	}
	return pgx.BeginFunc(ctx, s.db, func(tx pgx.Tx) error {
		if err := removeTx(ctx, tx, uid, id); err != nil {
			return err
		}
		return insertTx(ctx, tx, uid, in, &id)
	})
}

// insertTx records a validated operation and moves the account balances; id
// is nil for a new one. A transfer without an explicit received amount is
// converted at the stored rates.
func insertTx(ctx context.Context, tx pgx.Tx, uid int64, in TxInput, id *int64) error {
	from, err := lockAccount(ctx, tx, uid, in.Account)
	if err != nil {
		return err
	}

	if in.Type == "transfer" {
		to, err := lockAccount(ctx, tx, uid, in.ToAccount)
		if err != nil {
			return err
		}
		var got float64
		if in.Received != nil && *in.Received > 0 {
			got = *in.Received
		} else if got, err = convert(ctx, tx, in.Amount, from.cur, to.cur); err != nil {
			return err
		}
		if _, err := tx.Exec(ctx, `
			INSERT INTO transactions (id, user_id, date, title, type, account_id, to_account_id, amount, received, time)
			VALUES (COALESCE($9::bigint, nextval(pg_get_serial_sequence('transactions', 'id'))), $1, $2, $3, 'transfer', $4, $5, $6, $7, NULLIF($8, '')::time)`,
			uid, in.Date, in.Title, from.id, to.id, in.Amount, got, in.Time, id); err != nil {
			return err
		}
		if err := addBalance(ctx, tx, from.id, -in.Amount); err != nil {
			return err
		}
		return addBalance(ctx, tx, to.id, got)
	}

	if in.Type != "buy" || in.Close == nil {
		in.Close, in.CloseDate = nil, ""
	}
	if in.Type == "buy" || in.Type == "sell" {
		if from.kind != cryptoKind {
			return badRequest("Сделку можно записать только на крипто-счёт")
		}
		if in.Coin == from.cur {
			return badRequest("Монета сделки совпадает с валютой счёта")
		}
		if _, err := tx.Exec(ctx, `
			INSERT INTO transactions (id, user_id, date, title, type, account_id, amount, received, coin, time, close_price, close_date)
			VALUES (COALESCE($10::bigint, nextval(pg_get_serial_sequence('transactions', 'id'))), $1, $2, $3, $4, $5, $6, $7, $8, NULLIF($9, '')::time, $11, NULLIF($12, '')::date)`,
			uid, in.Date, in.Title, in.Type, from.id, in.Amount, *in.Received, in.Coin, in.Time, id, in.Close, in.CloseDate); err != nil {
			return err
		}
		// покупка уводит сумму со счёта, продажа приводит
		delta := in.Amount
		if in.Type == "buy" {
			delta = -delta
		}
		if err := addBalance(ctx, tx, from.id, delta); err != nil {
			return err
		}
		if in.Close == nil {
			return nil
		}
		// закрытие возвращает выручку; считается в базе, как и при откате
		_, err := tx.Exec(ctx, `UPDATE accounts SET balance = balance + $2::numeric(24, 8) * $3::numeric(32, 12) WHERE id = $1`,
			from.id, *in.Received, *in.Close)
		return err
	}

	var catID *int64
	var cid int64
	switch err := tx.QueryRow(ctx, `SELECT id FROM categories WHERE user_id = $1 AND name = $2`, uid, in.Category).Scan(&cid); {
	case err == nil:
		catID = &cid
	case !errors.Is(err, pgx.ErrNoRows):
		return err
	}
	if _, err := tx.Exec(ctx, `
		INSERT INTO transactions (id, user_id, date, title, type, category_id, category_name, account_id, amount, time)
		VALUES (COALESCE($10::bigint, nextval(pg_get_serial_sequence('transactions', 'id'))), $1, $2, $3, $4, $5, $6, $7, $8, NULLIF($9, '')::time)`,
		uid, in.Date, in.Title, in.Type, catID, in.Category, from.id, in.Amount, in.Time, id); err != nil {
		return err
	}
	delta := in.Amount
	if in.Type == "expense" {
		delta = -delta
	}
	return addBalance(ctx, tx, from.id, delta)
}

// DeleteTx removes an operation and rolls its effect back from the balances.
// maxSplitParts — на сколько частей можно разделить операцию
const maxSplitParts = 5

// SplitTx делит расход, доход или перевод на части: первая остаётся под тем же id,
// остальные записываются новыми операциями. Части в сумме — ровно исходная операция
// (и у перевода — зачисленное), поэтому остатки счетов не меняются.
func (s *Store) SplitTx(ctx context.Context, uid, id int64, in struct {
	Parts []TxInput `json:"parts"`
}) error {
	if len(in.Parts) < 2 || len(in.Parts) > maxSplitParts {
		return badRequest(fmt.Sprintf("Разделить можно на 2–%d части", maxSplitParts))
	}
	var amount, received float64
	for i := range in.Parts {
		p := &in.Parts[i]
		if err := p.validate(); err != nil {
			return err
		}
		if p.Type != in.Parts[0].Type || p.Account != in.Parts[0].Account || p.ToAccount != in.Parts[0].ToAccount {
			return badRequest("У частей должны быть тот же тип и те же счета")
		}
		amount += p.Amount
		if p.Type == "transfer" && p.Received != nil {
			received += *p.Received
		}
	}
	return pgx.BeginFunc(ctx, s.db, func(tx pgx.Tx) error {
		var typ string
		var was float64
		var wasGot *float64
		err := tx.QueryRow(ctx, `SELECT type, amount, received FROM transactions WHERE id = $1 AND user_id = $2 FOR UPDATE`, id, uid).
			Scan(&typ, &was, &wasGot)
		if errors.Is(err, pgx.ErrNoRows) {
			return notFound("Операция не найдена")
		}
		if err != nil {
			return err
		}
		if typ != "expense" && typ != "income" && typ != "transfer" {
			return badRequest("Разделить можно только расход, доход или перевод")
		}
		if typ != in.Parts[0].Type {
			return badRequest("Операция изменилась — обновите страницу")
		}
		// числа приходят из браузера float'ами: допуск — доля копейки
		stale := badRequest("Сумма частей не совпадает с операцией — обновите страницу")
		if math.Abs(amount-was) > 1e-6 {
			return stale
		}
		if typ == "transfer" && wasGot != nil && math.Abs(received-*wasGot) > 1e-6 {
			return stale
		}
		if err := removeTx(ctx, tx, uid, id); err != nil {
			return err
		}
		if err := insertTx(ctx, tx, uid, in.Parts[0], &id); err != nil {
			return err
		}
		for _, p := range in.Parts[1:] {
			if err := insertTx(ctx, tx, uid, p, nil); err != nil {
				return err
			}
		}
		return nil
	})
}

// MergeTx сводит расходы (или доходы) одного дня и одного счёта в одну операцию на их
// сумму: исходные удаляются, итоговая записывается под меньшим из их id. Остаток счёта
// не меняется — сумма та же, счёт тот же.
func (s *Store) MergeTx(ctx context.Context, uid int64, in struct {
	IDs    []int64 `json:"ids"`
	Result TxInput `json:"result"`
}) error {
	r := in.Result
	if err := r.validate(); err != nil {
		return err
	}
	if r.Type != "expense" && r.Type != "income" {
		return badRequest("Объединить можно только расходы или доходы")
	}
	ids := map[int64]bool{}
	for _, id := range in.IDs {
		ids[id] = true
	}
	if len(ids) < 2 {
		return badRequest("Выберите хотя бы две операции")
	}
	return pgx.BeginFunc(ctx, s.db, func(tx pgx.Tx) error {
		list := make([]int64, 0, len(ids))
		for id := range ids {
			list = append(list, id)
		}
		rows, _ := tx.Query(ctx, `
			SELECT t.id, t.type, a.name, t.amount, to_char(t.date, 'YYYY-MM-DD') FROM transactions t
			JOIN accounts a ON a.id = t.account_id
			WHERE t.user_id = $1 AND t.id = ANY($2) FOR UPDATE OF t`, uid, list)
		type row struct {
			id           int64
			typ, account string
			amount       float64
			date         string
		}
		got, err := pgx.CollectRows(rows, func(cr pgx.CollectableRow) (row, error) {
			var x row
			err := cr.Scan(&x.id, &x.typ, &x.account, &x.amount, &x.date)
			return x, err
		})
		if err != nil {
			return err
		}
		stale := badRequest("Операции изменились — обновите страницу")
		if len(got) != len(ids) {
			return stale
		}
		var sum float64
		keep := got[0].id
		for _, x := range got {
			if x.typ != r.Type || x.account != r.Account || x.date != r.Date {
				return badRequest("Объединяются операции одного дня, одного типа и одного счёта")
			}
			sum += x.amount
			keep = min(keep, x.id)
		}
		if math.Abs(sum-r.Amount) > 1e-6 {
			return stale
		}
		for _, x := range got {
			if err := removeTx(ctx, tx, uid, x.id); err != nil {
				return err
			}
		}
		return insertTx(ctx, tx, uid, r, &keep)
	})
}

func (s *Store) DeleteTx(ctx context.Context, uid, id int64) error {
	return pgx.BeginFunc(ctx, s.db, func(tx pgx.Tx) error { return removeTx(ctx, tx, uid, id) })
}

func removeTx(ctx context.Context, tx pgx.Tx, uid, id int64) error {
	var typ string
	var from int64
	var to *int64
	var amount float64
	var received *float64
	// выручку от закрытой покупки снимаем со счёта до удаления, тем же счётом в базе
	if _, err := tx.Exec(ctx, `
		UPDATE accounts a SET balance = a.balance - t.received * t.close_price
		FROM transactions t
		WHERE t.id = $1 AND t.user_id = $2 AND t.close_price IS NOT NULL AND a.id = t.account_id`, id, uid); err != nil {
		return err
	}
	err := tx.QueryRow(ctx, `
			DELETE FROM transactions WHERE id = $1 AND user_id = $2
			RETURNING type, account_id, to_account_id, amount, received`, id, uid).
		Scan(&typ, &from, &to, &amount, &received)
	if errors.Is(err, pgx.ErrNoRows) {
		return notFound("Операция не найдена")
	}
	if err != nil {
		return err
	}
	switch typ {
	case "transfer":
		if err := addBalance(ctx, tx, from, amount); err != nil {
			return err
		}
		return addBalance(ctx, tx, *to, -*received)
	case "income", "sell":
		return addBalance(ctx, tx, from, -amount)
	default: // расход и покупка
		return addBalance(ctx, tx, from, amount)
	}
}

type accountRef struct {
	id   int64
	cur  string
	kind string
}

func lockAccount(ctx context.Context, tx pgx.Tx, uid int64, name string) (accountRef, error) {
	var a accountRef
	err := tx.QueryRow(ctx, `SELECT id, currency, kind FROM accounts WHERE user_id = $1 AND name = $2 FOR UPDATE`, uid, name).Scan(&a.id, &a.cur, &a.kind)
	if errors.Is(err, pgx.ErrNoRows) {
		return a, badRequest("Нет счёта «" + name + "»")
	}
	return a, err
}

func addBalance(ctx context.Context, tx pgx.Tx, id int64, delta float64) error {
	_, err := tx.Exec(ctx, `UPDATE accounts SET balance = balance + $2 WHERE id = $1`, id, delta)
	return err
}

func convert(ctx context.Context, tx pgx.Tx, amount float64, from, to string) (float64, error) {
	if from == to {
		return amount, nil
	}
	rf, err := rubRate(ctx, tx, from)
	if err != nil {
		return 0, err
	}
	rt, err := rubRate(ctx, tx, to)
	if err != nil {
		return 0, err
	}
	return amount * rf / rt, nil
}

func rubRate(ctx context.Context, tx pgx.Tx, code string) (float64, error) {
	if code == "RUB" {
		return 1, nil
	}
	var rub float64
	err := tx.QueryRow(ctx, `SELECT rub FROM rates WHERE code = $1`, code).Scan(&rub)
	if errors.Is(err, pgx.ErrNoRows) {
		return 0, badRequest("Нет курса для " + code)
	}
	return rub, err
}

// ---- categories ----

type CategoryInput struct {
	Name   string `json:"name"`
	Parent *int64 `json:"parent"`
	Kind   string `json:"kind"`
	Icon   string `json:"icon"`
}

func (in *CategoryInput) validate() error {
	in.Name = strings.TrimSpace(in.Name)
	if in.Name == "" {
		return badRequest("Укажите название категории")
	}
	if in.Name == transferCategory {
		return badRequest("«" + transferCategory + "» — служебное название, выберите другое")
	}
	if in.Kind != "expense" && in.Kind != "income" {
		return badRequest("Категория бывает только расходной или доходной")
	}
	// an emoji, joined ones included, fits well within this
	in.Icon = strings.TrimSpace(in.Icon)
	if len(in.Icon) > 32 {
		return badRequest("Иконка — это один эмодзи")
	}
	return nil
}

// ---- crypto portfolios ----

// cryptoPortfolios returns the user's portfolios with their coins inside.
func (s *Store) cryptoPortfolios(ctx context.Context, uid int64) ([]CryptoPortfolio, error) {
	rows, _ := s.db.Query(ctx, `SELECT id, name, place FROM crypto_portfolios WHERE user_id = $1 ORDER BY id`, uid)
	ports, err := pgx.CollectRows(rows, func(r pgx.CollectableRow) (CryptoPortfolio, error) {
		p := CryptoPortfolio{Assets: []CryptoAsset{}, Pools: []Pool{}}
		err := r.Scan(&p.ID, &p.Name, &p.Place)
		return p, err
	})
	if err != nil {
		return nil, err
	}
	at := make(map[int64]int, len(ports))
	for i, p := range ports {
		at[p.ID] = i
	}
	rows, _ = s.db.Query(ctx, `
		SELECT portfolio_id, id, coin, amount, invested
		FROM crypto_assets WHERE user_id = $1 ORDER BY id`, uid)
	defer rows.Close()
	for rows.Next() {
		var portfolio int64
		var a CryptoAsset
		if err := rows.Scan(&portfolio, &a.ID, &a.Coin, &a.Amount, &a.Invested); err != nil {
			return nil, err
		}
		if i, ok := at[portfolio]; ok {
			ports[i].Assets = append(ports[i].Assets, a)
		}
	}
	if ports == nil {
		ports = []CryptoPortfolio{}
	}
	if err := rows.Err(); err != nil {
		return nil, err
	}
	pools, _, err := s.poolsOf(ctx, uid)
	if err != nil {
		return nil, err
	}
	for i := range ports {
		if list := pools[ports[i].ID]; list != nil {
			ports[i].Pools = list
		}
	}
	return ports, nil
}

type CryptoPortfolioInput struct {
	Name  string `json:"name"`
	Place string `json:"place"`
}

func (in *CryptoPortfolioInput) validate() error {
	in.Name, in.Place = strings.TrimSpace(in.Name), strings.TrimSpace(in.Place)
	if in.Name == "" {
		return badRequest("Укажите название портфеля")
	}
	return nil
}

// CryptoAssetInput carries the portfolio only on creation; an edit keeps the
// coin where it is.
type CryptoAssetInput struct {
	Portfolio int64   `json:"portfolio"`
	Coin      string  `json:"coin"`
	Amount    float64 `json:"amount"`
	Invested  float64 `json:"invested"`
}

func (in *CryptoAssetInput) validate() error {
	in.Coin = strings.ToUpper(strings.TrimSpace(in.Coin))
	if coinID(in.Coin) == "" {
		return badRequest("Неизвестная монета " + in.Coin)
	}
	if in.Amount < 0 || in.Invested < 0 {
		return badRequest("Количество и вложенная сумма не могут быть отрицательными")
	}
	return nil
}

func (s *Store) CreateCryptoPortfolio(ctx context.Context, uid int64, in CryptoPortfolioInput) error {
	if err := in.validate(); err != nil {
		return err
	}
	_, err := s.db.Exec(ctx, `INSERT INTO crypto_portfolios (user_id, name, place) VALUES ($1, $2, $3)`,
		uid, in.Name, in.Place)
	return err
}

func (s *Store) UpdateCryptoPortfolio(ctx context.Context, uid, id int64, in CryptoPortfolioInput) error {
	if err := in.validate(); err != nil {
		return err
	}
	tag, err := s.db.Exec(ctx, `
		UPDATE crypto_portfolios SET name = $3, place = $4 WHERE id = $1 AND user_id = $2`,
		id, uid, in.Name, in.Place)
	if err == nil && tag.RowsAffected() == 0 {
		return notFound("Портфель не найден")
	}
	return err
}

// DeleteCryptoPortfolio removes the portfolio with the coins in it.
func (s *Store) DeleteCryptoPortfolio(ctx context.Context, uid, id int64) error {
	tag, err := s.db.Exec(ctx, `DELETE FROM crypto_portfolios WHERE id = $1 AND user_id = $2`, id, uid)
	if err == nil && tag.RowsAffected() == 0 {
		return notFound("Портфель не найден")
	}
	return err
}

func (s *Store) CreateCryptoAsset(ctx context.Context, uid int64, in CryptoAssetInput) error {
	if err := in.validate(); err != nil {
		return err
	}
	var exists bool
	if err := s.db.QueryRow(ctx, `SELECT EXISTS (SELECT 1 FROM crypto_portfolios WHERE id = $1 AND user_id = $2)`,
		in.Portfolio, uid).Scan(&exists); err != nil {
		return err
	}
	if !exists {
		return notFound("Портфель не найден")
	}
	if err := s.coinIsFree(ctx, uid, in.Portfolio, in.Coin, 0); err != nil {
		return err
	}
	_, err := s.db.Exec(ctx, `
		INSERT INTO crypto_assets (user_id, portfolio_id, coin, amount, invested) VALUES ($1, $2, $3, $4, $5)`,
		uid, in.Portfolio, in.Coin, in.Amount, in.Invested)
	return err
}

func (s *Store) UpdateCryptoAsset(ctx context.Context, uid, id int64, in CryptoAssetInput) error {
	if err := in.validate(); err != nil {
		return err
	}
	var portfolio int64
	err := s.db.QueryRow(ctx, `SELECT portfolio_id FROM crypto_assets WHERE id = $1 AND user_id = $2`, id, uid).Scan(&portfolio)
	if errors.Is(err, pgx.ErrNoRows) {
		return notFound("Монета не найдена")
	}
	if err != nil {
		return err
	}
	if err := s.coinIsFree(ctx, uid, portfolio, in.Coin, id); err != nil {
		return err
	}
	_, err = s.db.Exec(ctx, `
		UPDATE crypto_assets SET coin = $3, amount = $4, invested = $5 WHERE id = $1 AND user_id = $2`,
		id, uid, in.Coin, in.Amount, in.Invested)
	return err
}

func (s *Store) DeleteCryptoAsset(ctx context.Context, uid, id int64) error {
	tag, err := s.db.Exec(ctx, `DELETE FROM crypto_assets WHERE id = $1 AND user_id = $2`, id, uid)
	if err == nil && tag.RowsAffected() == 0 {
		return notFound("Монета не найдена")
	}
	return err
}

// coinIsFree keeps one row per coin in a portfolio, so its amount is in one
// place; except is the id of the row being edited (0 when creating).
func (s *Store) coinIsFree(ctx context.Context, uid, portfolio int64, coin string, except int64) error {
	var taken bool
	err := s.db.QueryRow(ctx, `SELECT EXISTS (
		SELECT 1 FROM crypto_assets WHERE user_id = $1 AND portfolio_id = $2 AND coin = $3 AND id <> $4)`,
		uid, portfolio, coin, except).Scan(&taken)
	if err != nil {
		return err
	}
	if taken {
		return badRequest(coin + " уже есть в этом портфеле — откройте монету и измените количество")
	}
	return nil
}

// Reset empties the account: every operation, account, category and crypto
// portfolio of the user goes, and the default categories come back — the state of a fresh sign-up.
func (s *Store) Reset(ctx context.Context, uid int64) error {
	return pgx.BeginFunc(ctx, s.db, func(tx pgx.Tx) error {
		for _, q := range []string{
			`DELETE FROM transactions WHERE user_id = $1`,
			`DELETE FROM accounts WHERE user_id = $1`,
			`DELETE FROM categories WHERE user_id = $1`,
			`DELETE FROM crypto_portfolios WHERE user_id = $1`,
		} {
			if _, err := tx.Exec(ctx, q, uid); err != nil {
				return err
			}
		}
		return seedCategories(ctx, tx, uid)
	})
}

func seedCategories(ctx context.Context, tx pgx.Tx, uid int64) error {
	names := make([]string, len(defaultCategories))
	kinds := make([]string, len(defaultCategories))
	icons := make([]string, len(defaultCategories))
	for i, c := range defaultCategories {
		names[i], kinds[i], icons[i] = c.name, c.kind, c.icon
	}
	_, err := tx.Exec(ctx, `INSERT INTO categories (user_id, name, kind, icon) SELECT $1, unnest($2::text[]), unnest($3::text[]), unnest($4::text[])`,
		uid, names, kinds, icons)
	return err
}

func (s *Store) CreateCategory(ctx context.Context, uid int64, in CategoryInput) error {
	if err := in.validate(); err != nil {
		return err
	}
	return pgx.BeginFunc(ctx, s.db, func(tx pgx.Tx) error {
		if err := checkParent(ctx, tx, uid, 0, in); err != nil {
			return err
		}
		_, err := tx.Exec(ctx, `INSERT INTO categories (user_id, name, parent_id, kind, icon) VALUES ($1, $2, $3, $4, $5)`,
			uid, in.Name, in.Parent, in.Kind, in.Icon)
		return err
	})
}

// UpdateCategory renames or moves a category; its subtree takes on its kind
// and its operations take on the new name.
func (s *Store) UpdateCategory(ctx context.Context, uid, id int64, in CategoryInput) error {
	if err := in.validate(); err != nil {
		return err
	}
	return pgx.BeginFunc(ctx, s.db, func(tx pgx.Tx) error {
		if err := checkParent(ctx, tx, uid, id, in); err != nil {
			return err
		}
		tag, err := tx.Exec(ctx, `UPDATE categories SET name = $3, parent_id = $4, kind = $5, icon = $6 WHERE id = $1 AND user_id = $2`,
			id, uid, in.Name, in.Parent, in.Kind, in.Icon)
		if err != nil {
			return err
		}
		if tag.RowsAffected() == 0 {
			return notFound("Категория не найдена")
		}
		if _, err := tx.Exec(ctx, `
			WITH RECURSIVE down AS (
				SELECT id FROM categories WHERE parent_id = $1 AND user_id = $2
				UNION ALL
				SELECT c.id FROM categories c JOIN down ON c.parent_id = down.id
			)
			UPDATE categories SET kind = $3 WHERE id IN (SELECT id FROM down)`, id, uid, in.Kind); err != nil {
			return err
		}
		_, err = tx.Exec(ctx, `UPDATE transactions SET category_name = $3 WHERE category_id = $1 AND user_id = $2`, id, uid, in.Name)
		return err
	})
}

// checkParent rejects a parent that isn't the user's, a parent of another kind,
// a parent inside the category's own subtree and nesting deeper than
// maxCategoryDepth. id is 0 for a new category.
func checkParent(ctx context.Context, tx pgx.Tx, uid, id int64, in CategoryInput) error {
	if in.Parent == nil {
		return nil
	}
	var kind *string
	var parentDepth, height int
	var cyclic bool
	err := tx.QueryRow(ctx, `
		WITH RECURSIVE up AS (
			SELECT id, parent_id, kind, 0 AS depth FROM categories WHERE id = $1 AND user_id = $3
			UNION ALL
			SELECT c.id, c.parent_id, c.kind, up.depth + 1 FROM categories c JOIN up ON c.id = up.parent_id
		), down AS (
			SELECT id, 0 AS depth FROM categories WHERE id = $2 AND user_id = $3
			UNION ALL
			SELECT c.id, down.depth + 1 FROM categories c JOIN down ON c.parent_id = down.id
		)
		SELECT (SELECT kind FROM up WHERE depth = 0),
		       COALESCE((SELECT max(depth) FROM up), 0),
		       COALESCE((SELECT max(depth) FROM down), 0),
		       COALESCE((SELECT bool_or(id = $2) FROM up), false)`,
		*in.Parent, id, uid).Scan(&kind, &parentDepth, &height, &cyclic)
	switch {
	case err != nil:
		return err
	case kind == nil:
		return badRequest("Родительская категория не найдена")
	case cyclic:
		return badRequest("Категорию нельзя вложить в саму себя")
	case *kind != in.Kind:
		return badRequest("Родитель должен быть того же типа — доход или расход")
	case parentDepth+1+height > maxCategoryDepth:
		return badRequest("Вложенность — не больше четырёх уровней")
	}
	return nil
}

// CategoryOrder — всё дерево категорий одного типа после перетаскивания: каждая
// со своим родителем, в порядке обхода (родитель, потом его вложенные по порядку).
type CategoryOrder struct {
	Kind  string          `json:"kind"`
	Items []CategoryPlace `json:"items"`
}

type CategoryPlace struct {
	ID     int64  `json:"id"`
	Parent *int64 `json:"parent"`
}

// checkTree проверяет новое дерево: ровно категории have, родители — из них же,
// без циклов и не глубже четырёх уровней.
func (in CategoryOrder) checkTree(have map[int64]bool) error {
	stale := badRequest("Список категорий устарел — обновите страницу")
	if len(in.Items) != len(have) {
		return stale
	}
	parent := map[int64]*int64{}
	for _, it := range in.Items {
		if _, dup := parent[it.ID]; dup || !have[it.ID] {
			return stale
		}
		if it.Parent != nil && !have[*it.Parent] {
			return stale
		}
		parent[it.ID] = it.Parent
	}
	for _, it := range in.Items {
		depth := 0
		for p := parent[it.ID]; p != nil; p = parent[*p] {
			if *p == it.ID || depth > len(in.Items) {
				return badRequest("Категорию нельзя вложить в саму себя")
			}
			depth++
		}
		if depth > maxCategoryDepth {
			return badRequest("Вложенность — не больше четырёх уровней")
		}
	}
	return nil
}

// OrderCategories переставляет категории одного типа: родитель и место среди соседей.
// Операции ссылаются на категорию по id и названию, поэтому их это не трогает.
func (s *Store) OrderCategories(ctx context.Context, uid int64, in CategoryOrder) error {
	if in.Kind != "expense" && in.Kind != "income" {
		return badRequest("Категория бывает только расходной или доходной")
	}
	return pgx.BeginFunc(ctx, s.db, func(tx pgx.Tx) error {
		rows, _ := tx.Query(ctx, `SELECT id FROM categories WHERE user_id = $1 AND kind = $2 FOR UPDATE`, uid, in.Kind)
		ids, err := pgx.CollectRows(rows, pgx.RowTo[int64])
		if err != nil {
			return err
		}
		have := map[int64]bool{}
		for _, id := range ids {
			have[id] = true
		}
		if err := in.checkTree(have); err != nil {
			return err
		}
		batch := &pgx.Batch{}
		for i, it := range in.Items {
			batch.Queue(`UPDATE categories SET parent_id = $1, position = $2 WHERE id = $3 AND user_id = $4`, it.Parent, i+1, it.ID, uid)
		}
		return tx.SendBatch(ctx, batch).Close()
	})
}

// DeleteCategory lifts the children one level up. Operations keep the category name.
func (s *Store) DeleteCategory(ctx context.Context, uid, id int64) error {
	return pgx.BeginFunc(ctx, s.db, func(tx pgx.Tx) error {
		if _, err := tx.Exec(ctx, `
			UPDATE categories SET parent_id = (SELECT parent_id FROM categories WHERE id = $1 AND user_id = $2)
			WHERE parent_id = $1 AND user_id = $2`, id, uid); err != nil {
			return err
		}
		tag, err := tx.Exec(ctx, `DELETE FROM categories WHERE id = $1 AND user_id = $2`, id, uid)
		if err == nil && tag.RowsAffected() == 0 {
			return notFound("Категория не найдена")
		}
		return err
	})
}

// ---- rates ----

// UpsertRates stores rub prices per currency code from one source; the price
// also goes into the daily history under day (YYYY-MM-DD, "" — today).
func (s *Store) UpsertRates(ctx context.Context, rates map[string]float64, source, day string) error {
	batch := &pgx.Batch{}
	for code, rub := range rates {
		batch.Queue(`
			INSERT INTO rates (code, rub, source, updated_at) VALUES ($1, $2, $3, now())
			ON CONFLICT (code) DO UPDATE SET rub = EXCLUDED.rub, source = EXCLUDED.source, updated_at = EXCLUDED.updated_at`,
			code, rub, source)
		queueHistory(batch, code, day, rub)
	}
	return s.db.SendBatch(ctx, batch).Close()
}

// SetHistory записывает цены за один день, заменяя прежние.
func (s *Store) SetHistory(ctx context.Context, day string, rates map[string]float64) error {
	batch := &pgx.Batch{}
	for code, rub := range rates {
		queueHistory(batch, code, day, rub)
	}
	return s.db.SendBatch(ctx, batch).Close()
}

func queueHistory(batch *pgx.Batch, code, day string, rub float64) {
	batch.Queue(`
		INSERT INTO rate_history (code, day, rub) VALUES ($1, COALESCE(NULLIF($2, '')::date, CURRENT_DATE), $3)
		ON CONFLICT (code, day) DO UPDATE SET rub = EXCLUDED.rub`, code, day, rub)
}

// CurrentRub returns the stored rouble price of one unit of code.
func (s *Store) CurrentRub(ctx context.Context, code string) (float64, error) {
	var rub float64
	err := s.db.QueryRow(ctx, `SELECT rub FROM rates WHERE code = $1`, code).Scan(&rub)
	return rub, err
}

// HistoryDays says how many of the last historyDays days have a price for
// each code, so the backfill fetches only coins with gaps.
func (s *Store) HistoryDays(ctx context.Context) (map[string]int, error) {
	rows, _ := s.db.Query(ctx, `
		SELECT code, count(*) FROM rate_history
		WHERE day >= CURRENT_DATE - $1::int AND day < CURRENT_DATE GROUP BY code`, historyDays)
	out := map[string]int{}
	for rows.Next() {
		var code string
		var n int
		if err := rows.Scan(&code, &n); err != nil {
			return nil, err
		}
		out[code] = n
	}
	return out, rows.Err()
}

// AddHistory fills past days of one code; a day that already has a price keeps it.
func (s *Store) AddHistory(ctx context.Context, code string, days map[string]float64) error {
	batch := &pgx.Batch{}
	for day, rub := range days {
		batch.Queue(`
			INSERT INTO rate_history (code, day, rub) VALUES ($1, $2::date, $3)
			ON CONFLICT (code, day) DO NOTHING`, code, day, rub)
	}
	return s.db.SendBatch(ctx, batch).Close()
}
