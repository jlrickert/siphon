package fakeengine

import (
	"fmt"
	"strconv"
	"time"

	"github.com/jlrickert/siphon/engine"
)

// The shop is the dataset of the stack's fixtures (fixtures/*/shop.sql),
// with the same rows: 50 customers, 30 products, 400 orders and 1200 order
// items, dated back from 2026-01-01. Beside the tables the fake shop has a
// view, two routines, a trigger and an event, each with a definer.

// ShopTables are the shop's tables.
var ShopTables = []string{"customers", "order_items", "orders", "products"}

// ShopDefiner is the definer of the shop's views, routines, triggers and
// events.
const ShopDefiner = "root@localhost"

var shopEpoch = time.Date(2026, 1, 1, 0, 0, 0, 0, time.UTC)

func columns(spec ...string) []engine.Column {
	out := make([]engine.Column, 0, len(spec)/2)
	for i := 0; i+1 < len(spec); i += 2 {
		out = append(out, engine.Column{Name: spec[i], Type: spec[i+1]})
	}
	return out
}

// Shop returns a database holding the shop.
func Shop() *DB {
	db := NewDB()
	db.Charset = "utf8mb4"
	add := func(name string, cols []engine.Column) *Table {
		t := &Table{Def: TableDef{Name: name, Columns: cols, PrimaryKey: []string{"id"}}, Rows: [][]string{}}
		db.Tables[name] = t
		return t
	}
	stamp := func(t time.Time) string { return t.Format(TimeFormat) }

	customers := add("customers", columns("id", "int", "email", "text", "name", "text", "created_at", "time"))
	for seq := 1; seq <= 50; seq++ {
		customers.Rows = append(customers.Rows, []string{
			strconv.Itoa(seq), fmt.Sprintf("customer%d@example.com", seq), fmt.Sprintf("Customer %d", seq),
			stamp(shopEpoch.AddDate(0, 0, -3*seq)),
		})
	}
	products := add("products", columns("id", "int", "sku", "text", "name", "text", "price", "decimal", "created_at", "time"))
	prices := map[int]float64{}
	for seq := 1; seq <= 30; seq++ {
		prices[seq] = float64(5+(seq*7%190)) + 0.99
		products.Rows = append(products.Rows, []string{
			strconv.Itoa(seq), fmt.Sprintf("SKU-%04d", seq), fmt.Sprintf("Product %d", seq),
			fmt.Sprintf("%.2f", prices[seq]), stamp(shopEpoch.AddDate(0, 0, -5*seq)),
		})
	}
	orders := add("orders", columns("id", "int", "customer_id", "int", "status", "text", "total", "decimal", "created_at", "time"))
	items := add("order_items", columns("id", "int", "order_id", "int", "product_id", "int", "quantity", "int", "unit_price", "decimal"))
	statuses := []string{"open", "paid", "shipped", "cancelled"}
	item := 0
	for seq := 1; seq <= 400; seq++ {
		total := 0.0
		for n := 1; n <= 3; n++ {
			item++
			product := 1 + (seq*11+n*5)%30
			quantity := 1 + (seq+n)%4
			total += float64(quantity) * prices[product]
			items.Rows = append(items.Rows, []string{
				strconv.Itoa(item), strconv.Itoa(seq), strconv.Itoa(product), strconv.Itoa(quantity), fmt.Sprintf("%.2f", prices[product]),
			})
		}
		created := shopEpoch.AddDate(0, 0, -seq).Add(-time.Duration(seq*37%1440) * time.Minute)
		orders.Rows = append(orders.Rows, []string{
			strconv.Itoa(seq), strconv.Itoa(1 + seq*7%50), statuses[seq%4], fmt.Sprintf("%.2f", total), stamp(created),
		})
	}
	db.Views["order_totals"] = &Object{Definer: ShopDefiner}
	db.Routines["cancel_order"] = &Routine{Type: engine.Procedure, Definer: ShopDefiner}
	db.Routines["customer_spend"] = &Routine{Type: engine.Function, Definer: ShopDefiner}
	db.Triggers["trg_order_items_after_insert"] = &Trigger{Table: "order_items", Definer: ShopDefiner}
	db.Events["ev_cancel_stale_orders"] = &Object{Definer: ShopDefiner}
	return db
}
