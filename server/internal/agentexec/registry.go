package agentexec

import (
	"cmp"
	"fmt"
	"maps"
	"slices"
	"strings"
)

// Table indexes one capability. Register during assembly, before concurrent
// readers use Lookup or Keys. The zero table is ready to use.
type Table[T any] struct {
	entries map[AdapterKey]T
}

func (k AdapterKey) valid() bool {
	return strings.TrimSpace(string(k.Family)) != "" && strings.TrimSpace(string(k.Protocol)) != ""
}

func (t *Table[T]) Register(key AdapterKey, capability T) error {
	if !key.valid() {
		return fmt.Errorf("agentexec: incomplete adapter key %q/%q", key.Family, key.Protocol)
	}
	if _, exists := t.entries[key]; exists {
		return fmt.Errorf("agentexec: duplicate registration for %q/%q", key.Family, key.Protocol)
	}
	if t.entries == nil {
		t.entries = make(map[AdapterKey]T)
	}
	t.entries[key] = capability
	return nil
}

func (t *Table[T]) Lookup(key AdapterKey) (T, bool) {
	capability, ok := t.entries[key]
	return capability, ok
}

// Keys returns a fresh list in family order, then protocol order.
func (t *Table[T]) Keys() []AdapterKey {
	return slices.SortedFunc(maps.Keys(t.entries), func(a, b AdapterKey) int {
		return cmp.Or(cmp.Compare(a.Family, b.Family), cmp.Compare(a.Protocol, b.Protocol))
	})
}

// Registry lets an adapter provide exactly the capabilities it implements.
// The same key in two tables can be served by different implementations.
type Registry struct {
	Starters       Table[Starter]
	Senders        Table[Sender]
	Interrupters   Table[Interrupter]
	Stoppers       Table[Stopper]
	Discoverers    Table[Discoverer]
	HistoryReaders Table[HistoryReader]
	ModelCatalogs  Table[ModelCatalog]
	UsageReaders   Table[UsageReader]
	HookInstallers Table[HookInstaller]
	ModelInvokers  Table[ModelInvoker]
	Checkpointers  Table[Checkpointer]
	Restorers      Table[Restorer]
}
