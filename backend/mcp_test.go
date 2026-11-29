package main

import (
	"context"
	"encoding/json"
	"strings"
	"testing"
)

func TestMCPInitializeAndList(t *testing.T) {
	a := &API{}
	res, rerr := a.mcpCall(context.Background(), 1, rpcRequest{Method: "initialize", Params: json.RawMessage(`{"protocolVersion":"2025-03-26"}`)})
	if rerr != nil || res.(map[string]any)["protocolVersion"] != "2025-03-26" {
		t.Fatalf("initialize: %v %v", res, rerr)
	}
	res, _ = a.mcpCall(context.Background(), 1, rpcRequest{Method: "initialize", Params: json.RawMessage(`{"protocolVersion":"2099-01-01"}`)})
	if res.(map[string]any)["protocolVersion"] != mcpVersions[0] {
		t.Fatalf("неизвестная версия должна дать новейшую: %v", res)
	}
	res, _ = a.mcpCall(context.Background(), 1, rpcRequest{Method: "tools/list"})
	b, _ := json.Marshal(res)
	for _, name := range []string{"overview", "transactions", "report", "categories", "budgets", "crypto", "rates", "recurring"} {
		if !strings.Contains(string(b), `"name":"`+name+`"`) {
			t.Errorf("нет инструмента %s", name)
		}
	}
	if !strings.Contains(string(b), `"items":{"type":"string"}`) {
		t.Error("у массива codes нет items")
	}
	if _, rerr := a.mcpCall(context.Background(), 1, rpcRequest{Method: "resources/read"}); rerr == nil || rerr.Code != -32601 {
		t.Errorf("неизвестный метод: %v", rerr)
	}
}

func testMCPData() *mcpData {
	food, cafe := int64(1), int64(2)
	st := &State{
		Accounts: []Account{{ID: 1, Name: "Карта", Kind: "Карта", Cur: "RUB", Balance: 1000}, {ID: 2, Name: "Доллары", Kind: "Наличные", Cur: "USD", Balance: 10}},
		Cats: []Category{
			{ID: food, Name: "Еда", Kind: "expense"},
			{ID: cafe, Name: "Кафе", Kind: "expense", Parent: &food},
			{ID: 3, Name: "Кофе", Kind: "expense", Parent: &cafe},
			{ID: 4, Name: "Зарплата", Kind: "income"},
		},
		Txs: []Tx{
			{ID: 1, Date: "2026-11-20", Type: "expense", Cat: "Кофе", Acc: "Карта", V: -300, Title: "латте"},
			{ID: 2, Date: "2026-11-10", Type: "expense", Cat: "Еда", Acc: "Карта", V: -1000},
			{ID: 3, Date: "2026-11-05", Type: "expense", Cat: "Кафе", Acc: "Доллары", V: -2},
			{ID: 4, Date: "2026-11-01", Type: "income", Cat: "Зарплата", Acc: "Карта", V: 50000},
			{ID: 5, Date: "2026-11-02", Type: "transfer", Cat: transferCategory, Acc: "Карта", To: "Доллары", V: 900},
		},
		Rates:   map[string]Rate{"USD": {Rub: 100}},
		History: map[string]map[string]float64{"USD": {"2026-11-03": 90, "2026-11-04": 95}},
	}
	m := newMCPData(context.Background(), nil, 1, st)
	m.today = "2026-11-29"
	return m
}

func TestMCPRubOn(t *testing.T) {
	m := testMCPData()
	for day, want := range map[string]float64{"2026-11-04": 95, "2026-11-05": 95, "2026-11-01": 90, "2026-11-29": 100} {
		if got := m.rubOn("USD", day); got != want {
			t.Errorf("rubOn(%s) = %v, ждали %v", day, got, want)
		}
	}
}

func TestMCPReport(t *testing.T) {
	m := testMCPData()
	res, err := m.report(mcpArgs{From: "2026-11-01", To: "2026-11-30"})
	if err != nil {
		t.Fatal(err)
	}
	r := res.(map[string]any)
	if r["total_rub"] != 1490.0 { // 300 + 1000 + 2×95
		t.Fatalf("итог %v", r["total_rub"])
	}
	res, _ = m.report(mcpArgs{From: "2026-11-01", To: "2026-11-30", Category: "еда", Period: "week"})
	b, _ := json.Marshal(res)
	for _, want := range []string{`"name":"Кафе","rub":490`, `"name":"Еда","rub":1000`, `"period":"2026-11-16","rub":300`, `"category":"Еда"`} {
		if !strings.Contains(string(b), want) {
			t.Errorf("нет %s в %s", want, b)
		}
	}
	if _, err := m.report(mcpArgs{Category: "Нет такой"}); err == nil {
		t.Error("неизвестная категория должна быть ошибкой")
	}
}

func TestMCPTransactions(t *testing.T) {
	m := testMCPData()
	res, err := m.transactions(mcpArgs{Category: "Кафе"})
	if err != nil {
		t.Fatal(err)
	}
	r := res.(map[string]any)
	if r["found"] != 2 || r["expense_rub"] != 490.0 {
		t.Fatalf("по Кафе с подкатегориями: %v", r)
	}
	if tx := r["transactions"].([]mcpTx)[0]; tx.Path != "Еда › Кафе › Кофе" || tx.Comment != "латте" {
		t.Errorf("первая операция: %+v", tx)
	}
	res, _ = m.transactions(mcpArgs{Account: "доллары"})
	if res.(map[string]any)["found"] != 2 { // расход с него и перевод на него
		t.Errorf("по счёту: %v", res)
	}
	res, _ = m.transactions(mcpArgs{Search: "ЛАТТ", Limit: 1})
	if res.(map[string]any)["found"] != 1 {
		t.Errorf("поиск: %v", res)
	}
	if _, err := m.transactions(mcpArgs{From: "29.11.2026"}); err == nil {
		t.Error("дата не в ГГГГ-ММ-ДД должна быть ошибкой")
	}
}

func TestPeriodKey(t *testing.T) {
	if k := periodKey("2026-11-29", "week"); k != "2026-11-23" {
		t.Errorf("неделя воскресенья 29.11 начинается 23.11, а не %s", k)
	}
	if k := periodKey("2026-11-23", "week"); k != "2026-11-23" {
		t.Errorf("понедельник: %s", k)
	}
	if k := periodKey("2026-11-29", "month"); k != "2026-11" {
		t.Errorf("месяц: %s", k)
	}
}
