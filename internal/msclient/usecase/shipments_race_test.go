package usecase

import (
	"context"
	"encoding/json"
	"sync"
	"testing"
	"time"

	"warehouseHelper/internal/msclient/client"
)

// raceShipmentClient — заглушка для проверки очереди по заказу: первое создание
// отгрузки висит на gate, а состояние «отгрузка есть» появляется только после
// создания. Без очереди второй вызов успевает прочитать «отгрузок нет» и тоже
// уходит в CreateDemand — счётчик created это ловит.
type raceShipmentClient struct {
	mu      sync.Mutex
	demand  bool
	created int
	reached chan struct{} // первый уже внутри CreateDemand
	gate    chan struct{} // отпускает создание
	once    sync.Once
}

var _ OrderShipmentClient = (*raceShipmentClient)(nil)

func (c *raceShipmentClient) FetchOrderShipmentState(_ context.Context, _ string) (*client.MSOrderShipmentState, error) {
	c.mu.Lock()
	defer c.mu.Unlock()

	st := &client.MSOrderShipmentState{
		HREF: "https://api.moysklad.ru/api/remap/1.2/entity/customerorder/1",
		Name: "05754",
		Sum:  100,
	}
	if c.demand {
		st.Demands = []client.MSDemandMeta{{Meta: client.MSMeta{HREF: "https://api.moysklad.ru/api/remap/1.2/entity/demand/d-1"}}}
		st.ShippedSum = 100
	}

	return st, nil
}

func (c *raceShipmentClient) FetchDemandNewTemplate(_ context.Context, _ string) (json.RawMessage, error) {
	return json.RawMessage(`{"positions":{"rows":[]}}`), nil
}

func (c *raceShipmentClient) CreateDemand(_ context.Context, _ json.RawMessage) (*client.MSDemandRef, error) {
	c.mu.Lock()
	c.created++
	c.mu.Unlock()

	c.once.Do(func() { close(c.reached) })
	<-c.gate

	c.mu.Lock()
	c.demand = true
	c.mu.Unlock()

	return &client.MSDemandRef{ID: "d-1", Name: "0519"}, nil
}

func (c *raceShipmentClient) FetchDemandPositions(_ context.Context, _ string) ([]client.MSDemandPosition, error) {
	return nil, nil
}

func (c *raceShipmentClient) SetDemandPositionTrackingCodes(_ context.Context, _, _ string, _ []string) error {
	return nil
}

func (c *raceShipmentClient) UpdateDemandDescription(_ context.Context, _, _ string) error {
	return nil
}

func (c *raceShipmentClient) CreateRetireOrder(_ context.Context, _ string, _ []client.RetirePosition) (string, error) {
	return "00070", nil
}

// Два одновременных повода (кнопка «Отгрузить повторно» и фон экспорта РефГо,
// двойной запуск экспорта) не создают две отгрузки на один заказ: второй ждёт
// первого и видит уже созданную отгрузку (случай 22.12.2026 — две отгрузки с
// одним name, 412 на правке комментария).
func TestEnsureOrderShipmentSerializesPerOrder(t *testing.T) {
	msc := &raceShipmentClient{reached: make(chan struct{}), gate: make(chan struct{})}
	notifier := &stubWarehouseNotifier{}
	uc := NewOrderShipmentEnsurer(msc, notifier, &stubCZ2Marking{}, newStubNotices())

	var wg sync.WaitGroup
	run := func() {
		defer wg.Done()
		if err := uc.EnsureOrderShipment(context.Background(), "order-1", "05754", "751234"); err != nil {
			t.Errorf("EnsureOrderShipment: %v", err)
		}
	}

	wg.Add(2)
	go run()
	<-msc.reached // первый уже создаёт отгрузку

	go run() // второй повод по тому же заказу

	// Даём второму вызову дойти до чтения состояния: без очереди он успел бы
	// увидеть «отгрузок нет» и уйти в собственное создание.
	time.Sleep(100 * time.Millisecond)
	close(msc.gate)
	wg.Wait()

	if msc.created != 1 {
		t.Fatalf("создано отгрузок %d, want 1: второй вызов обязан ждать очередь", msc.created)
	}
	if len(notifier.messages) != 0 {
		t.Errorf("лишние сообщения в чат: %v", notifier.messages)
	}
}
