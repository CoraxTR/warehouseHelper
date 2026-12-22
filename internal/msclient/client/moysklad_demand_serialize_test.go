package client

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"sync"
	"testing"
	"time"

	"warehouseHelper/internal/config"
	"warehouseHelper/internal/msclient/workerpool"
)

// Два одновременных POST создания отгрузки по РАЗНЫМ заказам МС нумерует
// одинаково (живой случай 22.12.2026: две отгрузки с одним номером). Поэтому
// создание отгрузок идёт по одной на всё приложение — проверяем, что запросы
// не накладываются друг на друга.
func TestCreateDemandSerialized(t *testing.T) {
	var (
		mu       sync.Mutex
		inFlight int
		maxSeen  int
		calls    int
	)

	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		mu.Lock()
		inFlight++
		calls++
		if inFlight > maxSeen {
			maxSeen = inFlight
		}
		mu.Unlock()

		time.Sleep(60 * time.Millisecond)

		mu.Lock()
		inFlight--
		n := calls
		mu.Unlock()

		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(http.StatusOK)
		_, _ = w.Write([]byte(`{"id":"d-` + string(rune('0'+n)) + `","name":"000` + string(rune('0'+n)) + `"}`))
	}))
	t.Cleanup(server.Close)

	msCfg := &config.MSConfig{
		URLstart:         server.URL + "/entity/",
		AuthHeader:       "Bearer",
		Refs:             &config.MSRefs{OrgID: "org-test"},
		WarehouseAPIKEYS: []config.MSWorker{{Name: "wh-worker", APIKey: "wh-key"}},
		OthersAPIKEYS:    []config.MSWorker{{Name: "oth-worker", APIKey: "oth-key"}},
		TimeSpan:         time.Second,
		RequestCap:       1000,
	}

	pool := workerpool.NewMSWorkerPool(msCfg)
	t.Cleanup(pool.Stop)

	msac := &MSAPIClient{workerpool: pool, msConfig: msCfg}

	var wg sync.WaitGroup
	errs := make([]error, 2)
	for i := range 2 {
		wg.Add(1)
		go func(i int) {
			defer wg.Done()
			_, errs[i] = msac.CreateDemand(context.Background(), json.RawMessage(`{"name":""}`))
		}(i)
	}
	wg.Wait()

	for i, err := range errs {
		if err != nil {
			t.Errorf("вызов %d: %v", i, err)
		}
	}
	if maxSeen != 1 {
		t.Fatalf("одновременных POST создания отгрузки: %d, want 1 (номер даёт МС, очередь обязательна)", maxSeen)
	}
}
