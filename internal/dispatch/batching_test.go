package dispatch

import "testing"

func TestBatchFitRequiresCompatiblePickupAndDrop(t *testing.T) {
	worker := &Worker{settings: Settings{BatchMaxPickupKM: 1.5, BatchMaxDropKM: 3}}
	order := orderDetails{pickupLat: 12.9716, pickupLng: 77.5946, dropLat: 12.9816, dropLng: 77.6046}
	existing := activeOrder{
		id: "existing", status: "READY",
		pickupLat: 12.972, pickupLng: 77.595, dropLat: 12.982, dropLng: 77.605,
	}

	fit, detour := worker.batchFit(order, existing, 500, 12.9716, 77.5946, true)
	if !fit || detour <= 0 {
		t.Fatalf("nearby READY order fit=%v detour=%v, want a positive-distance fit", fit, detour)
	}
	existing.pickupLat = 13.1
	if fit, _ := worker.batchFit(order, existing, 500, 12.9716, 77.5946, true); fit {
		t.Fatal("far pickup unexpectedly fit")
	}
	existing.pickupLat = 12.972
	existing.dropLat = 13.1
	if fit, _ := worker.batchFit(order, existing, 500, 12.9716, 77.5946, true); fit {
		t.Fatal("far drop unexpectedly fit")
	}
}

func TestBatchFitPickedUpOrderRequiresNearbyRider(t *testing.T) {
	worker := &Worker{settings: Settings{BatchMaxPickupKM: 1.5, BatchMaxDropKM: 3}}
	order := orderDetails{pickupLat: 12.9716, pickupLng: 77.5946, dropLat: 12.9816, dropLng: 77.6046}
	existing := activeOrder{status: "PICKED_UP", dropLat: 12.982, dropLng: 77.605}
	if fit, _ := worker.batchFit(order, existing, 500, 12.972, 77.595, true); !fit {
		t.Fatal("nearby rider with a compatible picked-up order did not fit")
	}
	if fit, _ := worker.batchFit(order, existing, 500, 13.1, 77.595, true); fit {
		t.Fatal("far rider with a picked-up order unexpectedly fit")
	}
	if fit, _ := worker.batchFit(order, existing, 500, 0, 0, false); fit {
		t.Fatal("picked-up order without rider position unexpectedly fit")
	}
}
