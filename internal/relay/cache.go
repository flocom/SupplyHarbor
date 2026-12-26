package relay

import (
	"bytes"
	"compress/gzip"
	"container/list"
	"io"
	"sync"
	"time"
)

// cache garde les réponses en mémoire seulement, compressées, dans une taille limitée. Les moins
// utilisées partent d'abord.
type cache struct {
	mu    sync.Mutex
	max   int
	size  int
	seq   uint64 // numéro de la dernière réponse rangée
	order *list.List
	items map[string]*list.Element
}

type entry struct {
	key  string
	zip  []byte
	seq  uint64
	till time.Time // fin normale
	keep time.Time // fin du dépannage
}

func newCache(limit int) *cache {
	return &cache{max: limit, order: list.New(), items: map[string]*list.Element{}}
}

// get rend une réponse encore bonne ou, avec stale, encore assez récente pour dépanner.
func (c *cache) get(key string, now time.Time, stale bool) ([]byte, bool) {
	c.mu.Lock()
	el := c.items[key]
	if el == nil {
		c.mu.Unlock()
		return nil, false
	}
	e := el.Value.(*entry)
	if !now.Before(e.keep) {
		c.drop(el)
		c.mu.Unlock()
		return nil, false
	}
	if !stale && !now.Before(e.till) {
		c.mu.Unlock()
		return nil, false
	}
	c.order.MoveToFront(el)
	c.mu.Unlock()
	r, err := gzip.NewReader(bytes.NewReader(e.zip)) // Une entrée ne change jamais : inutile de garder le verrou.
	if err != nil {
		return nil, false
	}
	body, err := io.ReadAll(r)
	return body, err == nil
}

// mark est un repère dans le temps, pour since.
func (c *cache) mark() uint64 {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.seq
}

// since dit si une réponse a été rangée depuis le repère.
func (c *cache) since(key string, mark uint64) bool {
	c.mu.Lock()
	defer c.mu.Unlock()
	el := c.items[key]
	return el != nil && el.Value.(*entry).seq > mark
}

func (c *cache) put(key string, body []byte, now time.Time, ttl, stale time.Duration) {
	var b bytes.Buffer
	z, _ := gzip.NewWriterLevel(&b, gzip.BestSpeed)
	_, _ = z.Write(body)
	_ = z.Close()
	e := &entry{key: key, zip: bytes.Clone(b.Bytes()), till: now.Add(ttl), keep: now.Add(ttl + stale)}
	c.mu.Lock()
	defer c.mu.Unlock()
	if el := c.items[key]; el != nil {
		c.drop(el)
	}
	if e.weight() > c.max/4 {
		return
	}
	c.seq++
	e.seq = c.seq
	c.items[key] = c.order.PushFront(e)
	c.size += e.weight()
	for c.size > c.max {
		c.drop(c.order.Back())
	}
}

func (e *entry) weight() int { return len(e.zip) + len(e.key) + 200 }

func (c *cache) drop(el *list.Element) {
	e := c.order.Remove(el).(*entry)
	delete(c.items, e.key)
	c.size -= e.weight()
}

type saver struct{ account, shop int64 }

// save compte un appel économisé. L'écriture en base attend la prochaine passe d'entretien.
func (s *Service) save(account, shop int64) {
	s.mu.Lock()
	s.saved[saver{account, shop}]++
	s.mu.Unlock()
}

func (s *Service) flushSaved() {
	s.mu.Lock()
	list := s.saved
	s.saved = map[saver]int{}
	s.mu.Unlock()
	day := s.Day()
	for k, n := range list {
		if _, err := s.DB.Exec("INSERT INTO saved(day, account_id, shop_id, n) VALUES(?,?,?,?) ON CONFLICT(day, account_id, shop_id) DO UPDATE SET n = n+excluded.n", day, k.account, k.shop, n); err != nil {
			s.Log.Error("compteur", "erreur", err.Error())
			return
		}
	}
}
