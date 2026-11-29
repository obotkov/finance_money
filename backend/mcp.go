package main

// MCP-сервер (Model Context Protocol): ИИ-ассистенты — Claude, ChatGPT, Cursor и
// другие — подключаются к /api/mcp и читают данные пользователя инструментами:
// остатки, операции, отчёт по категориям, бюджеты, крипту, курсы. Только чтение —
// ни один инструмент ничего не меняет.
//
// Вход — личный ключ из Настроек (api_tokens, хранится SHA-256): заголовком
// «Authorization: Bearer <ключ>» или прямо в адресе /api/mcp/<ключ> — для клиентов,
// где заголовок не задать (коннекторы claude.ai и Claude Desktop). В журнал запросов
// адрес с ключом попадает без ключа (logPath в handlers.go).
//
// Транспорт — Streamable HTTP без сессий и без потока событий: каждый POST несёт
// JSON-RPC запрос (или пачку), ответ — обычный JSON.

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"math"
	"net/http"
	"sort"
	"strings"
	"time"
	"unicode/utf8"

	"github.com/jackc/pgx/v5"
)

const (
	apiTokenPrefix  = "pny_"
	maxAPITokens    = 10
	maxAPITokenName = 60
	mcpServerName   = "penny"
	mcpVersion      = "1.0.0"
)

// ---- ключи доступа ----

type APITokenInfo struct {
	ID         int64      `json:"id"`
	Name       string     `json:"name"`
	CreatedAt  time.Time  `json:"createdAt"`
	LastUsedAt *time.Time `json:"lastUsedAt"`
}

func (s *Store) APITokens(ctx context.Context, uid int64) ([]APITokenInfo, error) {
	rows, _ := s.db.Query(ctx, `SELECT id, name, created_at, last_used_at FROM api_tokens WHERE user_id = $1 ORDER BY id`, uid)
	return pgx.CollectRows(rows, func(r pgx.CollectableRow) (APITokenInfo, error) {
		var t APITokenInfo
		err := r.Scan(&t.ID, &t.Name, &t.CreatedAt, &t.LastUsedAt)
		return t, err
	})
}

// CreateAPIToken создаёт ключ и возвращает его — единственный раз, дальше есть только хеш.
func (s *Store) CreateAPIToken(ctx context.Context, uid int64, name string) (string, error) {
	name = strings.Join(strings.Fields(name), " ")
	if utf8.RuneCountInString(name) > maxAPITokenName {
		return "", badRequest(fmt.Sprintf("Название длиннее %d символов", maxAPITokenName))
	}
	if name == "" {
		name = "ИИ-ассистент"
	}
	var n int
	if err := s.db.QueryRow(ctx, `SELECT count(*) FROM api_tokens WHERE user_id = $1`, uid).Scan(&n); err != nil {
		return "", err
	}
	if n >= maxAPITokens {
		return "", badRequest(fmt.Sprintf("Ключей уже %d — удалите ненужный", maxAPITokens))
	}
	token := apiTokenPrefix + randomToken()
	_, err := s.db.Exec(ctx, `INSERT INTO api_tokens (user_id, token_hash, name) VALUES ($1, $2, $3)`, uid, hashToken(token), name)
	return token, err
}

func (s *Store) DeleteAPIToken(ctx context.Context, uid, id int64) error {
	tag, err := s.db.Exec(ctx, `DELETE FROM api_tokens WHERE id = $1 AND user_id = $2`, id, uid)
	if err == nil && tag.RowsAffected() == 0 {
		return notFound("Ключ не найден")
	}
	return err
}

// APITokenUser — владелец ключа или 0. Время последнего использования обновляется
// не чаще раза в минуту: ассистент шлёт запросы пачками.
func (s *Store) APITokenUser(ctx context.Context, token string) (int64, error) {
	if !strings.HasPrefix(token, apiTokenPrefix) {
		return 0, nil
	}
	var uid int64
	err := s.db.QueryRow(ctx, `
		UPDATE api_tokens SET last_used_at = CASE
			WHEN last_used_at IS NULL OR last_used_at < now() - interval '1 minute' THEN now() ELSE last_used_at END
		WHERE token_hash = $1 RETURNING user_id`, hashToken(token)).Scan(&uid)
	if errors.Is(err, pgx.ErrNoRows) {
		return 0, nil
	}
	return uid, err
}

// createAPIToken отвечает полным состоянием и новым ключом в newToken.
func (a *API) createAPIToken(w http.ResponseWriter, r *http.Request) {
	u, ok := a.requireUser(w, r)
	if !ok {
		return
	}
	var in struct {
		Name string `json:"name"`
	}
	if err := decode(r, &in); err != nil {
		a.fail(w, r, err)
		return
	}
	token, err := a.store.CreateAPIToken(r.Context(), u.ID, in.Name)
	if err != nil {
		a.fail(w, r, err)
		return
	}
	st, err := a.state(r.Context(), u)
	if err != nil {
		a.fail(w, r, err)
		return
	}
	writeJSON(w, http.StatusOK, struct {
		*State
		NewToken string `json:"newToken"`
	}{st, token})
}

// ---- протокол ----

type rpcRequest struct {
	JSONRPC string          `json:"jsonrpc"`
	ID      json.RawMessage `json:"id,omitempty"`
	Method  string          `json:"method"`
	Params  json.RawMessage `json:"params,omitempty"`
}

type rpcError struct {
	Code    int    `json:"code"`
	Message string `json:"message"`
}

type rpcResponse struct {
	JSONRPC string          `json:"jsonrpc"`
	ID      json.RawMessage `json:"id"`
	Result  any             `json:"result,omitempty"`
	Error   *rpcError       `json:"error,omitempty"`
}

// версии протокола, которые сервер понимает; первая — самая новая
var mcpVersions = []string{"2025-06-18", "2025-03-26", "2024-11-05"}

const mcpInstructions = `Penny — личный учёт финансов пользователя (penny.place). Инструменты только читают данные.
Суммы операций — в валюте счёта; поля *_rub — в рублях по курсу ЦБ/CoinGecko на день операции (за давние дни — по самому раннему известному курсу), остатки — по текущему курсу.
Категории вложены (до 4 уровней): фильтр по категории включает подкатегории. Переводы между счетами и сделки с монетами (buy/sell) не входят в доходы и расходы.
Даты — ГГГГ-ММ-ДД, «сегодня» — по Москве. Начинайте с overview, для вопросов «на что ушли деньги» — report, для конкретных трат — transactions.`

func (a *API) mcp(w http.ResponseWriter, r *http.Request) {
	token := r.PathValue("token")
	if h := r.Header.Get("Authorization"); token == "" && len(h) > 7 && strings.EqualFold(h[:7], "bearer ") {
		token = strings.TrimSpace(h[7:])
	}
	var uid int64
	if token != "" {
		var err error
		if uid, err = a.store.APITokenUser(r.Context(), token); err != nil {
			a.fail(w, r, err)
			return
		}
	}
	if uid == 0 {
		w.Header().Set("WWW-Authenticate", `Bearer realm="penny"`)
		writeJSON(w, http.StatusUnauthorized, errorBody("Нужен ключ доступа: создайте его в Настройках Penny → «ИИ-ассистенты (MCP)»"))
		return
	}

	var raw json.RawMessage
	if err := json.NewDecoder(r.Body).Decode(&raw); err != nil {
		writeJSON(w, http.StatusBadRequest, rpcResponse{JSONRPC: "2.0", ID: json.RawMessage("null"), Error: &rpcError{-32700, "Некорректный JSON"}})
		return
	}
	batch := len(raw) > 0 && raw[0] == '['
	var reqs []rpcRequest
	if batch {
		if err := json.Unmarshal(raw, &reqs); err != nil || len(reqs) == 0 {
			writeJSON(w, http.StatusBadRequest, rpcResponse{JSONRPC: "2.0", ID: json.RawMessage("null"), Error: &rpcError{-32600, "Некорректный запрос"}})
			return
		}
	} else {
		var req rpcRequest
		if err := json.Unmarshal(raw, &req); err != nil {
			writeJSON(w, http.StatusBadRequest, rpcResponse{JSONRPC: "2.0", ID: json.RawMessage("null"), Error: &rpcError{-32600, "Некорректный запрос"}})
			return
		}
		reqs = []rpcRequest{req}
	}

	var out []rpcResponse
	for _, req := range reqs {
		res, rerr := a.mcpCall(r.Context(), uid, req)
		if len(req.ID) == 0 || string(req.ID) == "null" {
			continue // уведомление: ответа не ждут
		}
		out = append(out, rpcResponse{JSONRPC: "2.0", ID: req.ID, Result: res, Error: rerr})
	}
	switch {
	case len(out) == 0:
		w.WriteHeader(http.StatusAccepted)
	case batch:
		writeJSON(w, http.StatusOK, out)
	default:
		writeJSON(w, http.StatusOK, out[0])
	}
}

func (a *API) mcpCall(ctx context.Context, uid int64, req rpcRequest) (any, *rpcError) {
	switch req.Method {
	case "initialize":
		var p struct {
			ProtocolVersion string `json:"protocolVersion"`
		}
		_ = json.Unmarshal(req.Params, &p)
		ver := mcpVersions[0]
		for _, v := range mcpVersions {
			if v == p.ProtocolVersion {
				ver = v
			}
		}
		return map[string]any{
			"protocolVersion": ver,
			"capabilities":    map[string]any{"tools": map[string]any{}},
			"serverInfo":      map[string]any{"name": mcpServerName, "title": "Penny — личные финансы", "version": mcpVersion},
			"instructions":    mcpInstructions,
		}, nil
	case "ping":
		return struct{}{}, nil
	case "tools/list":
		list := make([]map[string]any, len(mcpTools))
		for i, t := range mcpTools {
			list[i] = map[string]any{
				"name": t.Name, "title": t.Title, "description": t.Desc, "inputSchema": t.schema(),
				"annotations": map[string]any{"title": t.Title, "readOnlyHint": true, "openWorldHint": false},
			}
		}
		return map[string]any{"tools": list}, nil
	case "tools/call":
		var p struct {
			Name      string          `json:"name"`
			Arguments json.RawMessage `json:"arguments"`
		}
		if err := json.Unmarshal(req.Params, &p); err != nil {
			return nil, &rpcError{-32602, "Некорректные параметры"}
		}
		var tool *mcpTool
		for i := range mcpTools {
			if mcpTools[i].Name == p.Name {
				tool = &mcpTools[i]
			}
		}
		if tool == nil {
			return nil, &rpcError{-32602, "Нет инструмента " + p.Name}
		}
		res, err := a.runTool(ctx, uid, tool, p.Arguments)
		if err != nil {
			var ae *APIError
			if !errors.As(err, &ae) {
				a.log.Error("mcp tool failed", "tool", p.Name, "err", err)
				err = errors.New("Внутренняя ошибка сервера")
			}
			return mcpText(err.Error(), true), nil
		}
		b, _ := json.Marshal(res)
		return mcpText(string(b), false), nil
	case "notifications/initialized", "notifications/cancelled":
		return nil, nil
	}
	return nil, &rpcError{-32601, "Метод не поддерживается: " + req.Method}
}

func mcpText(text string, isError bool) map[string]any {
	return map[string]any{"content": []map[string]any{{"type": "text", "text": text}}, "isError": isError}
}

func (a *API) runTool(ctx context.Context, uid int64, tool *mcpTool, args json.RawMessage) (any, error) {
	in := mcpArgs{}
	if len(args) > 0 && string(args) != "null" {
		if err := json.Unmarshal(args, &in); err != nil {
			return nil, badRequest("Некорректные аргументы: " + err.Error())
		}
	}
	st, err := a.store.State(ctx, uid)
	if err != nil {
		return nil, err
	}
	return tool.Run(newMCPData(ctx, a.store, uid, st), in)
}

// ---- инструменты ----

type mcpParam struct {
	Name, Type, Desc string
	Enum             []string
}

type mcpTool struct {
	Name, Title, Desc string
	Params            []mcpParam
	Run               func(m *mcpData, in mcpArgs) (any, error)
}

func (t mcpTool) schema() map[string]any {
	props := map[string]any{}
	for _, p := range t.Params {
		s := map[string]any{"type": p.Type, "description": p.Desc}
		if len(p.Enum) > 0 {
			s["enum"] = p.Enum
		}
		if p.Type == "array" {
			s["items"] = map[string]any{"type": "string"}
		}
		props[p.Name] = s
	}
	return map[string]any{"type": "object", "properties": props, "additionalProperties": false}
}

// mcpArgs — все аргументы всех инструментов: каждый берёт свои.
type mcpArgs struct {
	From     string   `json:"from"`
	To       string   `json:"to"`
	Type     string   `json:"type"`
	Kind     string   `json:"kind"`
	Category string   `json:"category"`
	Account  string   `json:"account"`
	Search   string   `json:"search"`
	Period   string   `json:"period"`
	Month    string   `json:"month"`
	Codes    []string `json:"codes"`
	Limit    int      `json:"limit"`
}

var (
	pFrom = mcpParam{"from", "string", "Начало периода включительно, ГГГГ-ММ-ДД", nil}
	pTo   = mcpParam{"to", "string", "Конец периода включительно, ГГГГ-ММ-ДД", nil}
	pCat  = mcpParam{"category", "string", "Название категории (без учёта регистра); подкатегории включаются", nil}
)

var mcpTools = []mcpTool{
	{
		Name: "overview", Title: "Обзор финансов",
		Desc: "Счета с остатками (в валюте счёта и в рублях; у криптокошелька — монеты), всего на счетах, свободные деньги (карты и наличные), стоимость крипто-портфелей, доходы и расходы с начала месяца.",
		Run:  (*mcpData).overview,
	},
	{
		Name: "transactions", Title: "Операции",
		Desc: "Список операций с фильтрами, новые сначала. Типы: expense — расход, income — доход, transfer — перевод между счетами, buy/sell — покупка/продажа монеты на криптокошельке. Возвращает и суммы доходов и расходов по всем найденным операциям в рублях.",
		Params: []mcpParam{pFrom, pTo,
			{"type", "string", "Тип операции", []string{"expense", "income", "transfer", "buy", "sell"}},
			pCat,
			{"account", "string", "Название счёта (перевод находится и по счёту зачисления)", nil},
			{"search", "string", "Подстрока в комментарии, категории или счёте", nil},
			{"limit", "integer", "Сколько операций вернуть, по умолчанию 100, максимум 500", nil},
		},
		Run: (*mcpData).transactions,
	},
	{
		Name: "report", Title: "Отчёт по категориям",
		Desc: "Расходы или доходы за период в рублях по категориям: без category — по корневым, с category — по её подкатегориям (как провалиться в отчёте). period добавляет разбивку итога по дням, неделям или месяцам. По умолчанию — расходы текущего месяца.",
		Params: []mcpParam{pFrom, pTo,
			{"kind", "string", "Расходы или доходы, по умолчанию expense", []string{"expense", "income"}},
			pCat,
			{"period", "string", "Разбивка по времени", []string{"day", "week", "month"}},
		},
		Run: (*mcpData).report,
	},
	{
		Name: "categories", Title: "Категории",
		Desc:   "Дерево категорий с иконками и месячными лимитами бюджета.",
		Params: []mcpParam{{"kind", "string", "Только расходные или доходные", []string{"expense", "income"}}},
		Run:    (*mcpData).categories,
	},
	{
		Name: "budgets", Title: "Бюджеты",
		Desc:   "Месячные лимиты по категориям: лимит, потрачено (категория с подкатегориями, в рублях), остаток и процент.",
		Params: []mcpParam{{"month", "string", "Месяц ГГГГ-ММ, по умолчанию текущий", nil}},
		Run:    (*mcpData).budgets,
	},
	{
		Name: "crypto", Title: "Криптовалюта",
		Desc: "Крипто-портфели и монеты на криптокошельках: количество, цена, стоимость в USDT и рублях, вложено и прибыль (у портфелей), позиции в пулах ликвидности.",
		Run:  (*mcpData).crypto,
	},
	{
		Name: "rates", Title: "Курсы",
		Desc:   "Текущие курсы валют и монет к рублю (ЦБ, CoinGecko) и изменение за сутки.",
		Params: []mcpParam{{"codes", "array", "Коды, например [\"USD\",\"BTC\"]; без них — все", nil}},
		Run:    (*mcpData).rates,
	},
	{
		Name: "recurring", Title: "Регулярные операции",
		Desc: "Повторяющиеся расходы и доходы: сумма, счёт, категория, периодичность и дата следующей операции.",
		Run:  (*mcpData).recurring,
	},
}

// ---- данные для инструментов ----

type mcpData struct {
	ctx   context.Context
	s     *Store
	uid   int64
	st    *State
	today string
	cur   map[string]string // счёт → валюта
	cats  map[string]Category
	byID  map[int64]Category
	kids  map[int64][]Category
}

func newMCPData(ctx context.Context, s *Store, uid int64, st *State) *mcpData {
	m := &mcpData{ctx: ctx, s: s, uid: uid, st: st, today: moscowToday().Format(time.DateOnly),
		cur: map[string]string{}, cats: map[string]Category{}, byID: map[int64]Category{}, kids: map[int64][]Category{}}
	for _, a := range st.Accounts {
		m.cur[a.Name] = a.Cur
	}
	for _, c := range st.Cats {
		m.cats[strings.ToLower(c.Name)], m.byID[c.ID] = c, c
		if c.Parent != nil {
			m.kids[*c.Parent] = append(m.kids[*c.Parent], c)
		}
	}
	return m
}

func (m *mcpData) rate(code string) float64 {
	if code == "RUB" || code == "" {
		return 1
	}
	return m.st.Rates[code].Rub
}

// rubOn — курс на день, как на странице: за прошлые дни из истории, за день до
// начала истории — самый ранний известный, сегодня и без истории — текущий.
func (m *mcpData) rubOn(code, day string) float64 {
	if code == "RUB" || code == "" {
		return 1
	}
	h := m.st.History[code]
	if day >= m.today || len(h) == 0 {
		return m.rate(code)
	}
	if v := h[day]; v > 0 {
		return v
	}
	keys := make([]string, 0, len(h))
	for k := range h {
		keys = append(keys, k)
	}
	sort.Strings(keys)
	best := keys[0]
	for _, k := range keys {
		if k <= day {
			best = k
		}
	}
	if h[best] > 0 {
		return h[best]
	}
	return m.rate(code)
}

func (m *mcpData) usdt(rub float64) float64 {
	if r := m.rate("USDT"); r > 0 {
		return rub / r
	}
	return 0
}

// chain — категория и её предки от корня; неизвестная (удалённая) — сама по себе.
func (m *mcpData) chain(name string) []string {
	c, ok := m.cats[strings.ToLower(name)]
	if !ok {
		return []string{name}
	}
	out := []string{c.Name}
	for i := 0; i < 8 && c.Parent != nil; i++ {
		p, ok := m.byID[*c.Parent]
		if !ok {
			break
		}
		out = append([]string{p.Name}, out...)
		c = p
	}
	return out
}

func (m *mcpData) path(name string) string { return strings.Join(m.chain(name), " › ") }

func (m *mcpData) category(name string) (Category, error) {
	c, ok := m.cats[strings.ToLower(strings.TrimSpace(name))]
	if !ok {
		names := make([]string, len(m.st.Cats))
		for i, c := range m.st.Cats {
			names[i] = c.Name
		}
		return c, badRequest("Нет категории «" + name + "». Есть: " + strings.Join(names, ", "))
	}
	return c, nil
}

// subtree — названия категории и всех её подкатегорий.
func (m *mcpData) subtree(c Category) map[string]bool {
	out := map[string]bool{c.Name: true}
	var walk func(id int64, depth int)
	walk = func(id int64, depth int) {
		for _, k := range m.kids[id] {
			out[k.Name] = true
			if depth < 8 {
				walk(k.ID, depth+1)
			}
		}
	}
	walk(c.ID, 0)
	return out
}

func mcpDay(s, field string) (string, error) {
	s = strings.TrimSpace(s)
	if s == "" {
		return "", nil
	}
	if _, err := time.Parse(time.DateOnly, s); err != nil {
		return "", badRequest(field + ": дата должна быть в виде ГГГГ-ММ-ДД")
	}
	return s, nil
}

func (m *mcpData) period(in mcpArgs, defFrom string) (from, to string, err error) {
	if from, err = mcpDay(in.From, "from"); err != nil {
		return
	}
	if to, err = mcpDay(in.To, "to"); err != nil {
		return
	}
	if from == "" {
		from = defFrom
	}
	if to == "" && defFrom != "" {
		to = m.today
	}
	if from != "" && to != "" && from > to {
		err = badRequest("from позже to")
	}
	return
}

func round2(v float64) float64 { return math.Round(v*100) / 100 }
func round8(v float64) float64 { return math.Round(v*1e8) / 1e8 }

// poolRub — стоимость позиции в пуле по текущим ценам (как в summary.go).
func (m *mcpData) poolRub(p Pool) (a, b, rub float64) {
	var L float64
	for _, e := range p.Events {
		L += e.Liquidity
	}
	if !(L > 1e-12) || !(m.rate(p.CoinB) > 0) {
		return 0, 0, 0
	}
	a, b = poolAmounts(L, m.rate(p.CoinA)/m.rate(p.CoinB), p.Min, p.Max)
	return a, b, a*m.rate(p.CoinA) + b*m.rate(p.CoinB)
}

// accountCoins — монеты на криптокошельке: открытые сделки и движения пулов
// (как accountCoinHeld и holdings() на странице).
func (m *mcpData) accountCoins(a Account) map[string]float64 {
	held := map[string]float64{}
	for _, t := range m.st.Txs {
		if t.Acc != a.Name || t.Got == nil || t.Close != nil {
			continue
		}
		switch t.Type {
		case "buy":
			held[t.GotCur] += *t.Got
		case "sell":
			held[t.GotCur] -= *t.Got
		}
	}
	for _, p := range a.Pools {
		for _, e := range p.Events {
			if p.CoinA != a.Cur {
				held[p.CoinA] += e.AssetA
			}
			if p.CoinB != a.Cur {
				held[p.CoinB] += e.AssetB
			}
		}
	}
	for c, q := range held {
		if !(q > 1e-12) {
			delete(held, c)
		}
	}
	return held
}

type mcpCoin struct {
	Coin      string   `json:"coin"`
	Amount    float64  `json:"amount"`
	PriceUSDT float64  `json:"price_usdt"`
	USDT      float64  `json:"usdt"`
	Rub       float64  `json:"rub"`
	Invested  *float64 `json:"invested_usdt,omitempty"`
	Profit    *float64 `json:"profit_usdt,omitempty"`
}

func (m *mcpData) coin(code string, amount float64) mcpCoin {
	rub := amount * m.rate(code)
	return mcpCoin{Coin: code, Amount: round8(amount), PriceUSDT: round8(m.usdt(m.rate(code))), USDT: round2(m.usdt(rub)), Rub: round2(rub)}
}

type mcpPool struct {
	Pair  string  `json:"pair"`
	Range string  `json:"range"`
	Place string  `json:"place,omitempty"`
	A     float64 `json:"amount_a"`
	B     float64 `json:"amount_b"`
	USDT  float64 `json:"usdt"`
	Rub   float64 `json:"rub"`
	In    bool    `json:"in_range"`
}

func (m *mcpData) pools(list []Pool) ([]mcpPool, float64) {
	var out []mcpPool
	var total float64
	for _, p := range list {
		a, b, rub := m.poolRub(p)
		if rub <= 0.005 {
			continue
		}
		price := 0.0
		if m.rate(p.CoinB) > 0 {
			price = m.rate(p.CoinA) / m.rate(p.CoinB)
		}
		total += rub
		out = append(out, mcpPool{Pair: p.CoinA + "/" + p.CoinB, Range: fmt.Sprintf("%g–%g", p.Min, p.Max), Place: p.Place,
			A: round8(a), B: round8(b), USDT: round2(m.usdt(rub)), Rub: round2(rub), In: price >= p.Min && price <= p.Max})
	}
	return out, total
}

func (m *mcpData) overview(mcpArgs) (any, error) {
	type acc struct {
		Name    string             `json:"name"`
		Kind    string             `json:"kind"`
		Cur     string             `json:"currency"`
		Balance float64            `json:"balance"`
		Rub     float64            `json:"rub"`
		Coins   map[string]float64 `json:"coins,omitempty"`
		PoolRub float64            `json:"pools_rub,omitempty"`
	}
	var accs []acc
	var total, free float64
	for _, a := range m.st.Accounts {
		x := acc{Name: a.Name, Kind: a.Kind, Cur: a.Cur, Balance: round8(a.Balance)}
		v := a.Balance * m.rate(a.Cur)
		if a.Kind == cryptoKind {
			x.Coins = map[string]float64{}
			for c, q := range m.accountCoins(a) {
				x.Coins[c] = round8(q)
				v += q * m.rate(c)
			}
			_, pr := m.pools(a.Pools)
			x.PoolRub, v = round2(pr), v+pr
		}
		x.Rub = round2(v)
		total += v
		if a.Kind == "Карта" || a.Kind == "Наличные" {
			free += v
		}
		accs = append(accs, x)
	}
	var ports float64
	for _, p := range m.st.Crypto {
		for _, as := range p.Assets {
			ports += as.Amount * m.rate(as.Coin)
		}
		_, pr := m.pools(p.Pools)
		ports += pr
	}
	monthFrom := m.today[:8] + "01"
	var inc, exp float64
	for _, t := range m.st.Txs {
		if t.Date < monthFrom || t.Date > m.today {
			continue
		}
		v := math.Abs(t.V) * m.rubOn(m.cur[t.Acc], t.Date)
		switch t.Type {
		case "income":
			inc += v
		case "expense":
			exp += v
		}
	}
	return map[string]any{
		"today":                  m.today,
		"accounts":               accs,
		"total_rub":              round2(total),
		"free_rub":               round2(free),
		"crypto_portfolios_rub":  round2(ports),
		"crypto_portfolios_usdt": round2(m.usdt(ports)),
		"month":                  map[string]any{"from": monthFrom, "income_rub": round2(inc), "expense_rub": round2(exp), "net_rub": round2(inc - exp)},
		"note":                   "total_rub — все счета вместе с монетами на криптокошельках; крипто-портфели в него не входят, как и на странице «Сводка».",
	}, nil
}

type mcpTx struct {
	ID       int64    `json:"id"`
	Date     string   `json:"date"`
	Time     string   `json:"time,omitempty"`
	Type     string   `json:"type"`
	Category string   `json:"category,omitempty"`
	Path     string   `json:"category_path,omitempty"`
	Account  string   `json:"account"`
	To       string   `json:"to_account,omitempty"`
	Amount   float64  `json:"amount"`
	Cur      string   `json:"currency"`
	Got      *float64 `json:"received,omitempty"`
	GotCur   string   `json:"received_currency,omitempty"`
	Rub      float64  `json:"rub"`
	Comment  string   `json:"comment,omitempty"`
	Closed   string   `json:"closed,omitempty"`
}

func (m *mcpData) transactions(in mcpArgs) (any, error) {
	from, to, err := m.period(in, "")
	if err != nil {
		return nil, err
	}
	var cats map[string]bool
	if in.Category != "" {
		c, err := m.category(in.Category)
		if err != nil {
			return nil, err
		}
		cats = m.subtree(c)
	}
	limit := in.Limit
	if limit <= 0 {
		limit = 100
	}
	limit = min(limit, 500)
	acc, q := strings.ToLower(strings.TrimSpace(in.Account)), strings.ToLower(strings.TrimSpace(in.Search))
	if acc != "" {
		found := false
		for name := range m.cur {
			found = found || strings.ToLower(name) == acc
		}
		if !found {
			return nil, badRequest("Нет счёта «" + in.Account + "»")
		}
	}
	items := []mcpTx{}
	var count int
	var inc, exp float64
	for _, t := range m.st.Txs {
		if (from != "" && t.Date < from) || (to != "" && t.Date > to) || (in.Type != "" && t.Type != in.Type) {
			continue
		}
		if cats != nil && !cats[t.Cat] {
			continue
		}
		if acc != "" && strings.ToLower(t.Acc) != acc && strings.ToLower(t.To) != acc {
			continue
		}
		if q != "" && !strings.Contains(strings.ToLower(t.Title+"\n"+t.Cat+"\n"+t.Acc+"\n"+t.To), q) {
			continue
		}
		cur := m.cur[t.Acc]
		rub := math.Abs(t.V) * m.rubOn(cur, t.Date)
		switch t.Type {
		case "income":
			inc += rub
		case "expense":
			exp += rub
		}
		count++
		if len(items) >= limit {
			continue
		}
		x := mcpTx{ID: t.ID, Date: t.Date, Time: t.Time, Type: t.Type, Account: t.Acc, To: t.To,
			Amount: round8(math.Abs(t.V)), Cur: cur, Rub: round2(rub), Comment: t.Title}
		if t.Type == "income" || t.Type == "expense" {
			x.Category = t.Cat
			if p := m.path(t.Cat); p != t.Cat {
				x.Path = p
			}
		}
		if t.Got != nil {
			g := round8(*t.Got)
			x.Got, x.GotCur = &g, t.GotCur
		}
		if t.Close != nil {
			x.Closed = fmt.Sprintf("закрыта %s по %g %s", t.CloseDate, *t.Close, cur)
		}
		items = append(items, x)
	}
	return map[string]any{
		"found": count, "shown": len(items),
		"income_rub": round2(inc), "expense_rub": round2(exp),
		"transactions": items,
	}, nil
}

// periodKey — день, понедельник недели или месяц операции.
func periodKey(day, period string) string {
	switch period {
	case "month":
		return day[:7]
	case "week":
		d, err := time.Parse(time.DateOnly, day)
		if err != nil {
			return day
		}
		return d.AddDate(0, 0, -((int(d.Weekday()) + 6) % 7)).Format(time.DateOnly)
	}
	return day
}

func (m *mcpData) report(in mcpArgs) (any, error) {
	from, to, err := m.period(in, m.today[:8]+"01")
	if err != nil {
		return nil, err
	}
	kind := in.Kind
	if kind == "" {
		kind = "expense"
	}
	if kind != "expense" && kind != "income" {
		return nil, badRequest("kind — expense или income")
	}
	if in.Period != "" && in.Period != "day" && in.Period != "week" && in.Period != "month" {
		return nil, badRequest("period — day, week или month")
	}
	sel := ""
	if in.Category != "" {
		c, err := m.category(in.Category)
		if err != nil {
			return nil, err
		}
		sel = c.Name
	}
	type row struct {
		Name     string  `json:"name"`
		Rub      float64 `json:"rub"`
		Share    float64 `json:"share_pct"`
		Count    int     `json:"count"`
		Children bool    `json:"has_subcategories,omitempty"`
		Icon     string  `json:"icon,omitempty"`
	}
	byCat := map[string]*row{}
	byPeriod := map[string]float64{}
	var total float64
	var count int
	for _, t := range m.st.Txs {
		if t.Type != kind || t.Date < from || t.Date > to {
			continue
		}
		ch := m.chain(t.Cat)
		bucket := ch[0]
		if sel != "" {
			i := -1
			for j, n := range ch {
				if n == sel {
					i = j
				}
			}
			if i < 0 {
				continue
			}
			bucket = sel
			if i+1 < len(ch) {
				bucket = ch[i+1]
			}
		}
		v := math.Abs(t.V) * m.rubOn(m.cur[t.Acc], t.Date)
		total += v
		count++
		r := byCat[bucket]
		if r == nil {
			r = &row{Name: bucket}
			if c, ok := m.cats[strings.ToLower(bucket)]; ok {
				r.Icon, r.Children = c.Icon, len(m.kids[c.ID]) > 0 && bucket != sel
			}
			byCat[bucket] = r
		}
		r.Rub += v
		r.Count++
		if in.Period != "" {
			byPeriod[periodKey(t.Date, in.Period)] += v
		}
	}
	rows := make([]row, 0, len(byCat))
	for _, r := range byCat {
		if total > 0 {
			r.Share = math.Round(r.Rub/total*1000) / 10
		}
		r.Rub = round2(r.Rub)
		rows = append(rows, *r)
	}
	sort.Slice(rows, func(i, j int) bool { return rows[i].Rub > rows[j].Rub })
	out := map[string]any{"from": from, "to": to, "kind": kind, "total_rub": round2(total), "count": count, "categories": rows}
	if sel != "" {
		out["category"] = m.path(sel)
		out["note"] = "Строка с названием самой категории — операции прямо в ней, без подкатегории."
	}
	if in.Period != "" {
		keys := make([]string, 0, len(byPeriod))
		for k := range byPeriod {
			keys = append(keys, k)
		}
		sort.Strings(keys)
		series := make([]map[string]any, len(keys))
		for i, k := range keys {
			series[i] = map[string]any{"period": k, "rub": round2(byPeriod[k])}
		}
		out["by_period"] = series
	}
	return out, nil
}

func (m *mcpData) categories(in mcpArgs) (any, error) {
	limits := map[string]float64{}
	for _, b := range m.st.Budgets {
		limits[b.Category] = b.Amount
	}
	type node struct {
		Name     string  `json:"name"`
		Kind     string  `json:"kind"`
		Icon     string  `json:"icon,omitempty"`
		Budget   float64 `json:"monthly_budget_rub,omitempty"`
		Children []node  `json:"children,omitempty"`
	}
	var build func(list []Category, depth int) []node
	build = func(list []Category, depth int) []node {
		var out []node
		for _, c := range list {
			if in.Kind != "" && c.Kind != in.Kind {
				continue
			}
			n := node{Name: c.Name, Kind: c.Kind, Icon: c.Icon, Budget: limits[c.Name]}
			if depth < 8 {
				n.Children = build(m.kids[c.ID], depth+1)
			}
			out = append(out, n)
		}
		return out
	}
	var roots []Category
	for _, c := range m.st.Cats {
		if c.Parent == nil {
			roots = append(roots, c)
		}
	}
	return map[string]any{"categories": build(roots, 0)}, nil
}

func (m *mcpData) budgets(in mcpArgs) (any, error) {
	month := strings.TrimSpace(in.Month)
	if month == "" {
		month = moscowMonth()
	}
	if _, err := time.Parse("2006-01", month); err != nil {
		return nil, badRequest("month — в виде ГГГГ-ММ")
	}
	usage, err := m.s.budgetUsage(m.ctx, m.uid, month)
	if err != nil {
		return nil, err
	}
	out := []map[string]any{}
	for _, u := range usage {
		pct := 0.0
		if u.Limit > 0 {
			pct = math.Round(u.Spent/u.Limit*1000) / 10
		}
		out = append(out, map[string]any{"category": m.path(u.Category), "limit_rub": round2(u.Limit), "spent_rub": round2(u.Spent),
			"left_rub": round2(u.Limit - u.Spent), "used_pct": pct})
	}
	return map[string]any{"month": month, "budgets": out}, nil
}

func (m *mcpData) crypto(mcpArgs) (any, error) {
	type holder struct {
		Name     string    `json:"name"`
		Kind     string    `json:"kind"`
		Place    string    `json:"place,omitempty"`
		Coins    []mcpCoin `json:"coins"`
		Pools    []mcpPool `json:"pools,omitempty"`
		USDT     float64   `json:"total_usdt"`
		Rub      float64   `json:"total_rub"`
		Invested *float64  `json:"invested_usdt,omitempty"`
		Profit   *float64  `json:"profit_usdt,omitempty"`
	}
	out := []holder{}
	for _, p := range m.st.Crypto {
		h := holder{Name: p.Name, Kind: "портфель", Place: p.Place, Coins: []mcpCoin{}}
		var rub, inv float64
		for _, a := range p.Assets {
			c := m.coin(a.Coin, a.Amount)
			i, pr := round2(a.Invested), round2(c.USDT-a.Invested)
			c.Invested, c.Profit = &i, &pr
			h.Coins = append(h.Coins, c)
			rub += a.Amount * m.rate(a.Coin)
			inv += a.Invested
		}
		pools, pr := m.pools(p.Pools)
		for _, pl := range p.Pools {
			for _, e := range pl.Events {
				inv += e.Invested
			}
		}
		h.Pools, rub = pools, rub+pr
		h.Rub, h.USDT = round2(rub), round2(m.usdt(rub))
		i, profit := round2(inv), round2(m.usdt(rub)-inv)
		h.Invested, h.Profit = &i, &profit
		out = append(out, h)
	}
	for _, a := range m.st.Accounts {
		if a.Kind != cryptoKind {
			continue
		}
		h := holder{Name: a.Name, Kind: "криптокошелёк (счёт в " + a.Cur + ")", Coins: []mcpCoin{}}
		rub := a.Balance * m.rate(a.Cur)
		if math.Abs(a.Balance) > 1e-9 {
			h.Coins = append(h.Coins, m.coin(a.Cur, a.Balance))
		}
		for c, q := range m.accountCoins(a) {
			h.Coins = append(h.Coins, m.coin(c, q))
			rub += q * m.rate(c)
		}
		pools, pr := m.pools(a.Pools)
		h.Pools, rub = pools, rub+pr
		h.Rub, h.USDT = round2(rub), round2(m.usdt(rub))
		out = append(out, h)
	}
	for i := range out {
		sort.Slice(out[i].Coins, func(a, b int) bool { return out[i].Coins[a].Rub > out[i].Coins[b].Rub })
	}
	return map[string]any{"holders": out, "usdt_rub": round2(m.rate("USDT"))}, nil
}

func (m *mcpData) rates(in mcpArgs) (any, error) {
	want := map[string]bool{}
	for _, c := range in.Codes {
		want[strings.ToUpper(strings.TrimSpace(c))] = true
	}
	yday := moscowToday().AddDate(0, 0, -1).Format(time.DateOnly)
	codes := make([]string, 0, len(m.st.Rates))
	for c := range m.st.Rates {
		if len(want) == 0 || want[c] {
			codes = append(codes, c)
		}
	}
	sort.Strings(codes)
	out := []map[string]any{}
	for _, c := range codes {
		r := m.st.Rates[c]
		x := map[string]any{"code": c, "rub": round8(r.Rub), "source": r.Source, "updated_at": r.UpdatedAt.In(moscow).Format("2006-01-02 15:04 MSK")}
		if u := m.rate("USDT"); u > 0 && c != "USDT" {
			x["usdt"] = round8(r.Rub / u)
		}
		if was := m.st.History[c][yday]; was > 0 {
			x["change_24h_pct"] = math.Round((r.Rub/was-1)*10000) / 100
		}
		out = append(out, x)
	}
	return map[string]any{"rates": out}, nil
}

func (m *mcpData) recurring(mcpArgs) (any, error) {
	out := []map[string]any{}
	for _, r := range m.st.Recurring {
		f := recurringFreqs[r.Freq]
		if f == "" {
			f = r.Freq
		}
		x := map[string]any{"type": r.Type, "category": m.path(r.Category), "account": r.Account, "amount": r.Amount,
			"currency": m.cur[r.Account], "frequency": f, "start": r.Start, "next": r.Next}
		if r.Title != "" {
			x["comment"] = r.Title
		}
		out = append(out, x)
	}
	return map[string]any{"recurring": out}, nil
}
