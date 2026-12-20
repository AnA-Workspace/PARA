# Paid ledger storage slice

This internal-only slice stores paid budget scopes and attempts in the same SQLite file as free quota, but in separate tables. A single SQLite `BEGIN IMMEDIATE` transaction checks project, API-key, and provider-account limits and inserts the request-attempt reservation. It is not wired to gateway routes and does not enable paid traffic.

Prices are version 1, one explicit currency, integer micros per million input/output tokens. The combined amount rounds up to the next micro and then applies a minimum. Prices not yet effective, expired, malformed, or in a different currency fail closed.

Only a pending pre-send attempt can be refunded. `MarkUncertain` retains the reservation across restart. Settlement is idempotent for the same actual amount; a larger actual charge is retained and therefore blocks subsequent reservations. Operators remain responsible for upstream spending caps.

`quota.Open` migrates schema 0/1 atomically to version 2, preserving existing free quota tables and rows. Paid storage is not automatically migrated by `OpenPaid`; it must already be initialized by the quota store.
