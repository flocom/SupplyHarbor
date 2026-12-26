CREATE TABLE settings (
  key   TEXT PRIMARY KEY,
  value TEXT NOT NULL
);
CREATE TABLE sessions (
  hash       TEXT PRIMARY KEY,
  csrf       TEXT NOT NULL,
  scope      TEXT NOT NULL, -- 'code' : code d'installation accepté ; 'admin' : administrateur connecté
  created_at INTEGER NOT NULL,
  seen_at    INTEGER NOT NULL
);
CREATE TABLE ae_apps (
  id         INTEGER PRIMARY KEY AUTOINCREMENT,
  name       TEXT NOT NULL,
  app_key    TEXT NOT NULL,
  app_secret TEXT NOT NULL,           -- chiffré
  rate_ms    INTEGER NOT NULL DEFAULT 1000,
  created_at INTEGER NOT NULL,
  deleted_at INTEGER NOT NULL DEFAULT 0
);
CREATE TABLE accounts (
  id               INTEGER PRIMARY KEY AUTOINCREMENT,
  supplier         TEXT NOT NULL,     -- 'aliexpress' | 'cj'
  name             TEXT NOT NULL,
  app_id           INTEGER NOT NULL DEFAULT 0,
  api_key          TEXT NOT NULL DEFAULT '', -- chiffré (CJ)
  key_hash         TEXT NOT NULL DEFAULT '',
  access_token     TEXT NOT NULL DEFAULT '', -- chiffré
  refresh_token    TEXT NOT NULL DEFAULT '', -- chiffré
  open_id          TEXT NOT NULL DEFAULT '', -- chiffré (CJ)
  access_expires   INTEGER NOT NULL DEFAULT 0,
  refresh_expires  INTEGER NOT NULL DEFAULT 0,
  refreshable      INTEGER NOT NULL DEFAULT 0,
  ext_id           TEXT NOT NULL DEFAULT '', -- identifiant du compte chez le fournisseur
  ext_label        TEXT NOT NULL DEFAULT '',
  level            INTEGER NOT NULL DEFAULT 1, -- requêtes par seconde (CJ)
  ip_whitelist     INTEGER NOT NULL DEFAULT 0,
  disabled         INTEGER NOT NULL DEFAULT 0,
  stopped          INTEGER NOT NULL DEFAULT 0, -- arrêt d'urgence des achats
  suspended_at     INTEGER NOT NULL DEFAULT 0,
  reconnect        INTEGER NOT NULL DEFAULT 0, -- autorisation refusée : reconnexion nécessaire
  points_remaining INTEGER NOT NULL DEFAULT -1,
  points_total     INTEGER NOT NULL DEFAULT 0,
  points_at        INTEGER NOT NULL DEFAULT 0,
  balance          INTEGER NOT NULL DEFAULT 0, -- centimes USD
  balance_at       INTEGER NOT NULL DEFAULT 0,
  balance_min      INTEGER NOT NULL DEFAULT 0,
  webhook_token    TEXT NOT NULL DEFAULT '',
  webhook_url      TEXT NOT NULL DEFAULT '',  -- adresse enregistrée chez CJ
  webhook_at       INTEGER NOT NULL DEFAULT 0,
  webhook_error    TEXT NOT NULL DEFAULT '',
  created_at       INTEGER NOT NULL,
  deleted_at       INTEGER NOT NULL DEFAULT 0
);
CREATE TABLE shops (
  id             INTEGER PRIMARY KEY AUTOINCREMENT,
  code           TEXT NOT NULL UNIQUE,
  name           TEXT NOT NULL,
  webhook_url    TEXT NOT NULL DEFAULT '',
  ae_account     INTEGER NOT NULL DEFAULT 0,
  cj_account     INTEGER NOT NULL DEFAULT 0,
  purchases      INTEGER NOT NULL DEFAULT 0,
  real_mode      INTEGER NOT NULL DEFAULT 0,
  allow_balance  INTEGER NOT NULL DEFAULT 0, -- payType 2 autorisé
  key_id         TEXT NOT NULL DEFAULT '',
  key_secret     TEXT NOT NULL DEFAULT '',   -- chiffré
  key_at         INTEGER NOT NULL DEFAULT 0,
  created_at     INTEGER NOT NULL
);
CREATE UNIQUE INDEX shops_key ON shops(key_id) WHERE key_id <> '';
-- Plafonds par jour. currency '' : nombre d'achats ; sinon montant en centimes.
CREATE TABLE caps (
  scope    TEXT NOT NULL, -- 'shop' | 'account'
  scope_id INTEGER NOT NULL,
  currency TEXT NOT NULL,
  max      INTEGER NOT NULL,
  PRIMARY KEY (scope, scope_id, currency)
);
CREATE TABLE nonces (
  key_id TEXT NOT NULL,
  nonce  TEXT NOT NULL,
  at     INTEGER NOT NULL,
  PRIMARY KEY (key_id, nonce)
) WITHOUT ROWID;
CREATE INDEX nonces_at ON nonces(at);
CREATE TABLE orders (
  id              INTEGER PRIMARY KEY AUTOINCREMENT,
  shop_id         INTEGER NOT NULL REFERENCES shops(id),
  supplier        TEXT NOT NULL,
  reference       TEXT NOT NULL, -- référence de la boutique
  sent_reference  TEXT NOT NULL, -- référence envoyée au fournisseur
  account_id      INTEGER NOT NULL,
  fingerprint     TEXT NOT NULL DEFAULT '',
  state           TEXT NOT NULL,
  attempts        INTEGER NOT NULL DEFAULT 0,
  amount          INTEGER NOT NULL DEFAULT 0, -- centimes
  currency        TEXT NOT NULL DEFAULT '',
  shop_order      TEXT NOT NULL DEFAULT '',
  sandbox         INTEGER NOT NULL DEFAULT 0,
  pay_type        INTEGER NOT NULL DEFAULT 0,
  result          TEXT NOT NULL DEFAULT '', -- réponse réduite aux numéros, montants et états
  code            TEXT NOT NULL DEFAULT '', -- dernier code du fournisseur
  note            TEXT NOT NULL DEFAULT '',
  supplier_status TEXT NOT NULL DEFAULT '',
  tracking        TEXT NOT NULL DEFAULT '',
  final           INTEGER NOT NULL DEFAULT 0,
  imported        INTEGER NOT NULL DEFAULT 0,
  day             TEXT NOT NULL DEFAULT '',
  lookups         INTEGER NOT NULL DEFAULT 0,
  lookup_at       INTEGER NOT NULL DEFAULT 0,
  created_at      INTEGER NOT NULL,
  updated_at      INTEGER NOT NULL,
  UNIQUE (shop_id, supplier, reference)
);
CREATE INDEX orders_state ON orders(state);
CREATE INDEX orders_day ON orders(day);
CREATE INDEX orders_sent ON orders(supplier, sent_reference);
CREATE TABLE order_numbers (
  supplier TEXT NOT NULL,
  number   TEXT NOT NULL,
  order_id INTEGER NOT NULL REFERENCES orders(id),
  PRIMARY KEY (supplier, number)
) WITHOUT ROWID;
CREATE INDEX order_numbers_order ON order_numbers(order_id);
CREATE TABLE webhooks (
  id           INTEGER PRIMARY KEY AUTOINCREMENT,
  account_id   INTEGER NOT NULL,
  message_id   TEXT NOT NULL,
  type         TEXT NOT NULL,
  shop_id      INTEGER NOT NULL DEFAULT 0,
  order_id     INTEGER NOT NULL DEFAULT 0,
  state        TEXT NOT NULL, -- pending | delivered | failed | unassigned | ignored | expired
  payload      BLOB,          -- chiffré, effacé après livraison
  order_number TEXT NOT NULL DEFAULT '',
  reference    TEXT NOT NULL DEFAULT '',
  attempts     INTEGER NOT NULL DEFAULT 0,
  next_at      INTEGER NOT NULL DEFAULT 0,
  last_error   TEXT NOT NULL DEFAULT '',
  created_at   INTEGER NOT NULL,
  done_at      INTEGER NOT NULL DEFAULT 0,
  UNIQUE (account_id, message_id)
);
CREATE INDEX webhooks_state ON webhooks(state, next_at);
CREATE TABLE calls (
  day        TEXT NOT NULL,
  account_id INTEGER NOT NULL,
  shop_id    INTEGER NOT NULL,
  op         TEXT NOT NULL,
  n          INTEGER NOT NULL DEFAULT 0,
  errors     INTEGER NOT NULL DEFAULT 0,
  limited    INTEGER NOT NULL DEFAULT 0,
  PRIMARY KEY (day, account_id, shop_id, op)
) WITHOUT ROWID;
CREATE TABLE errors (
  id         INTEGER PRIMARY KEY AUTOINCREMENT,
  at         INTEGER NOT NULL,
  account_id INTEGER NOT NULL,
  shop_id    INTEGER NOT NULL,
  op         TEXT NOT NULL,
  code       TEXT NOT NULL
);
CREATE TABLE alerts (
  id         INTEGER PRIMARY KEY AUTOINCREMENT,
  key        TEXT NOT NULL UNIQUE,
  text       TEXT NOT NULL,
  created_at INTEGER NOT NULL,
  sent_at    INTEGER NOT NULL DEFAULT 0,
  tries      INTEGER NOT NULL DEFAULT 0,
  closed_at  INTEGER NOT NULL DEFAULT 0
);
-- Comptes CJ vus depuis cette adresse IP (au plus 3 sur 24 h, sauf liste blanche).
CREATE TABLE cj_ip (
  key_hash   TEXT PRIMARY KEY,
  account_id INTEGER NOT NULL,
  last_at    INTEGER NOT NULL
);
CREATE TABLE pauses (
  scope    TEXT PRIMARY KEY,
  until_at INTEGER NOT NULL,
  n        INTEGER NOT NULL
);
