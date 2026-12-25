| Metric | Result |
|---|---:|
| Orders created / delivered / stuck | 300 / 300 / 0 |
| Riders used | 91 |
| Dispatch latency p50 / p95 / max (s) | 0.57 / 1.49 / 7.26 |
| End-to-end delivery p50 / p95 (s) | 72.53 / 114.86 |
| Accept success rate | 300 / 313 (95.8%) |
| Offers expired | 42 |
| Pings per second achieved | 18.31 |
| Average ETA events per tracked order | 14.80 |
| b4cb2799-d754-43e6-8074-d7fafc821e61 | 13 ETA, 6 status, 8 rider_location; ended DELIVERED=true |
| 2b1bbf49-3c18-47cb-9798-ef605bb6ff25 | 12 ETA, 6 status, 7 rider_location; ended DELIVERED=true |
| 71b83cf0-f677-4a20-b651-f0c43f9ac4d4 | 10 ETA, 6 status, 5 rider_location; ended DELIVERED=true |
| 6399196a-023f-4a4b-a443-97681bf6fe5e | 16 ETA, 6 status, 11 rider_location; ended DELIVERED=true |
| c400bdff-917a-49bb-9200-1a16102d7b17 | 16 ETA, 6 status, 15 rider_location; ended DELIVERED=true |
| 1931484b-6c18-44de-ab9d-67aed229e673 | 19 ETA, 6 status, 14 rider_location; ended DELIVERED=true |
| 1bb98151-88cc-45c0-91a9-460093a2d191 | 12 ETA, 6 status, 9 rider_location; ended DELIVERED=true |
| 69093478-16ab-40c2-bb1f-e353cbdaf43e | 22 ETA, 6 status, 17 rider_location; ended DELIVERED=true |
| 7fe06b79-d8d3-45c9-9c58-4e227e01f89c | 14 ETA, 6 status, 9 rider_location; ended DELIVERED=true |
| 3f59a2e3-78ff-431a-9c15-5f08b6682874 | 14 ETA, 6 status, 9 rider_location; ended DELIVERED=true |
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
