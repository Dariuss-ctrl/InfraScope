package config

import "testing"

func env(vars map[string]string) func(string) string {
	return func(key string) string { return vars[key] }
}

func TestLoadDefaults(t *testing.T) {
	cfg, err := load(env(nil))
	if err != nil || cfg.HTTPAddr != DefaultHTTPAddr || cfg.Products != 10_000 || cfg.InitialStock != 1_000_000 {
		t.Errorf("load() = %+v, %v", cfg, err)
	}
}

func TestLoadOverrides(t *testing.T) {
	cfg, err := load(env(map[string]string{
		"INVENTORY_HTTP_ADDR": ":9000", "INVENTORY_PRODUCTS": "500", "INVENTORY_INITIAL_STOCK": "0",
	}))
	if err != nil || cfg.HTTPAddr != ":9000" || cfg.Products != 500 || cfg.InitialStock != 0 {
		t.Errorf("load() = %+v, %v", cfg, err)
	}
}

func TestLoadRejectsBadValues(t *testing.T) {
	for _, vars := range []map[string]string{
		{"INVENTORY_PRODUCTS": "0"},
		{"INVENTORY_PRODUCTS": "many"},
		{"INVENTORY_INITIAL_STOCK": "-1"},
		{"INVENTORY_INITIAL_STOCK": "lots"},
	} {
		if _, err := load(env(vars)); err == nil {
			t.Errorf("%v accepted", vars)
		}
	}
}
