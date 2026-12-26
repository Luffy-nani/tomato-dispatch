| Metric | Result |
|---|---:|
| Orders created / delivered / stuck | 40 / 40 / 0 |
| Riders used | 17 |
| Dispatch latency p50 / p95 / max (s) | 1.25 / 2.22 / 2.87 |
| End-to-end delivery p50 / p95 (s) | 77.44 / 119.70 |
| Accept success rate | 40 / 43 (93.0%) |
| Offers expired | 8 |
| Pings per second achieved | 3.50 |
| Average ETA events per tracked order | 18.10 |
| 1dba4d70-3e18-4ac6-bdf6-d16b42277a4f | 13 ETA, 6 status, 8 rider_location; ended DELIVERED=true |
| 154f65fd-e13c-414e-a34c-490617171599 | 12 ETA, 6 status, 7 rider_location; ended DELIVERED=true |
| fb0b9d4a-068b-47ad-bc07-a852870b01c7 | 19 ETA, 6 status, 14 rider_location; ended DELIVERED=true |
| a2459a77-ad0e-471e-b5e2-e95fcc48e242 | 12 ETA, 6 status, 7 rider_location; ended DELIVERED=true |
| c2a8463b-5a93-4e93-89fd-4c55d7374701 | 18 ETA, 5 status, 13 rider_location; ended DELIVERED=true |
| cadf1871-31ab-4a6f-af26-21b7a71cbd1a | 20 ETA, 6 status, 15 rider_location; ended DELIVERED=true |
| 4100afcc-da46-42a6-91f0-fcb44b1e0484 | 24 ETA, 6 status, 19 rider_location; ended DELIVERED=true |
| 405ab060-e14c-4eeb-af62-f923caa1938e | 15 ETA, 6 status, 10 rider_location; ended DELIVERED=true |
| cc67727b-654f-43b5-a241-bf68b628d633 | 18 ETA, 6 status, 13 rider_location; ended DELIVERED=true |
| d980215a-3d99-4490-84ec-6b3ff122c39d | 30 ETA, 6 status, 25 rider_location; ended DELIVERED=true |
| 5xx responses | 0 |
| 429 responses | 0 |

| Invariant | Result |
|---|---|
| No order accepted by two riders | PASS |
| Rider load never exceeded capacity | PASS |
| Every order reached DELIVERED | PASS |
| Duplicate creates replayed the same order id | PASS |
| Duplicate webhooks returned duplicate | PASS |
| Late accepts returned 409 OFFER_EXPIRED | PASS |
| Tracking streams ended on DELIVERED | PASS |
| Zero 5xx responses | PASS |
| Zero 429 responses | PASS |
| No workflow errors | PASS |
