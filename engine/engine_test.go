package engine_test

import (
	"encoding/json"
	"fmt"
	"testing"

	"github.com/jlrickert/siphon/engine"
	"github.com/stretchr/testify/require"
)

func TestPassword_NeverPrintsItself(t *testing.T) {
	t.Parallel()
	target := engine.Target{Name: "prod", Credential: engine.Password{Value: "hunter2"}}
	for _, text := range []string{
		fmt.Sprint(target), fmt.Sprintf("%v", target), fmt.Sprintf("%+v", target), fmt.Sprintf("%#v", target),
		fmt.Sprint(target.Credential),
	} {
		require.NotContains(t, text, "hunter2")
	}
	data, err := json.Marshal(target)
	require.NoError(t, err)
	require.NotContains(t, string(data), "hunter2")
}

func TestPolicy_AllowsDatabase(t *testing.T) {
	t.Parallel()
	require.True(t, engine.Policy{}.AllowsDatabase("anything"))
	p := engine.Policy{Databases: []string{"shop", "app_*"}}
	require.True(t, p.AllowsDatabase("shop"))
	require.True(t, p.AllowsDatabase("app_one"))
	require.False(t, p.AllowsDatabase("mysql"))
	require.False(t, p.AllowsDatabase("shop2"))
}

func TestObject_String(t *testing.T) {
	t.Parallel()
	require.Equal(t, "orders", engine.Object{Name: "orders"}.String())
	require.Equal(t, "audit.log", engine.Object{Schema: "audit", Name: "log"}.String())
}

func TestTarget_Label(t *testing.T) {
	t.Parallel()
	require.Equal(t, "prod", engine.Target{Name: "prod"}.Label())
	require.Equal(t, "db:3306", engine.Target{Address: engine.Address{Host: "db", Port: 3306}}.Label())
	require.Equal(t, "[::1]:3306", engine.Target{Address: engine.Address{Host: "::1", Port: 3306}}.Label())
	require.Equal(t, "/data/app.db", engine.Target{Address: engine.Address{Path: "/data/app.db"}}.Label())
}

func TestContent(t *testing.T) {
	t.Parallel()
	require.True(t, engine.ContentAll.Structure())
	require.True(t, engine.ContentAll.Data())
	require.False(t, engine.ContentStructure.Data())
	require.False(t, engine.ContentDataAppend.Structure())
	require.True(t, engine.ContentDataReplace.Data())
}

func TestKind(t *testing.T) {
	t.Parallel()
	for _, k := range engine.Kinds() {
		require.True(t, k.Valid())
	}
	require.False(t, engine.Kind("oracle").Valid())
}

func TestStepName(t *testing.T) {
	t.Parallel()
	orders := engine.Coverage{Kind: engine.CoverTable, Table: engine.Object{Schema: "sales", Name: "orders"}}
	require.Equal(t, "data sales.orders#2", engine.StepName("data", orders, 2))
	require.Equal(t, "views", engine.StepName("views", engine.Coverage{Kind: engine.CoverViews}, 0))
}
