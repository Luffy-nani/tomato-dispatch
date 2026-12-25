| Metric | Result |
|---|---:|
| Orders created / delivered / stuck | 300 / 300 / 0 |
| Riders used | 99 |
| Dispatch latency p50 / p95 / max (s) | 0.69 / 2.15 / 6.83 |
| End-to-end delivery p50 / p95 (s) | 85.94 / 130.21 |
| Accept success rate | 300 / 317 (94.6%) |
| Offers expired | 67 |
| Pings per second achieved | 18.28 |
| Average ETA events per tracked order | 15.40 |
| 4cbe7388-84d1-4272-adca-be8eaf38a1b7 | 19 ETA, 6 status, 14 rider_location; ended DELIVERED=true |
| 09964b65-0470-4757-91d2-374e1d2ecfdc | 13 ETA, 6 status, 9 rider_location; ended DELIVERED=true |
| 751354fd-1c0c-484e-a02c-ee524a99819e | 16 ETA, 6 status, 13 rider_location; ended DELIVERED=true |
| b8b5233a-5c78-4e38-8339-f031456b504b | 18 ETA, 6 status, 13 rider_location; ended DELIVERED=true |
| e02718ea-c615-432f-9254-bb9d0393b98f | 16 ETA, 6 status, 11 rider_location; ended DELIVERED=true |
| 61436648-ef82-48d9-a2b2-86f44ba7bc9c | 16 ETA, 6 status, 12 rider_location; ended DELIVERED=true |
| bfe0b510-bae8-4af8-bf76-2bbee8b4ce1e | 9 ETA, 6 status, 4 rider_location; ended DELIVERED=true |
| a26b0d5d-76c6-4442-ae66-ac2a9df9f909 | 16 ETA, 6 status, 12 rider_location; ended DELIVERED=true |
| 941a2a58-27e5-4134-9eae-9a732eebe637 | 14 ETA, 6 status, 9 rider_location; ended DELIVERED=true |
| c4c1f076-e197-4ca2-b488-3afca0d9f365 | 17 ETA, 6 status, 12 rider_location; ended DELIVERED=true |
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
