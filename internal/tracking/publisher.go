package tracking

import (
	"context"
	"encoding/json"
	"log/slog"
	"time"

	"github.com/redis/go-redis/v9"
)

type OrderChangeNotifier struct {
	client redis.UniversalClient
}

func NewOrderChangeNotifier(client redis.UniversalClient) *OrderChangeNotifier {
	return &OrderChangeNotifier{client: client}
}

func (n *OrderChangeNotifier) OrderChanged(ctx context.Context, orderID string) {
	PublishOrderChanged(ctx, n.client, orderID)
}

func PublishOrderChanged(ctx context.Context, client redis.UniversalClient, orderID string) {
	payload, err := json.Marshal(map[string]string{"type": "status"})
	if err != nil {
		slog.Error("marshal tracking status notification failed", "order_id", orderID, "error", err)
		return
	}
	publishCtx, cancel := context.WithTimeout(context.WithoutCancel(ctx), 2*time.Second)
	defer cancel()
	if err := client.Publish(publishCtx, orderChannelPrefix+orderID, payload).Err(); err != nil {
		slog.Error("publish tracking status notification failed", "order_id", orderID, "error", err)
	}
}
