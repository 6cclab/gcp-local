package console

import (
	"context"
	"encoding/json"
	"sync"
)

// The part of catalog.json the server reads: which operation lists each
// top-level type, and how it pages.
type catalogFile struct {
	Services []struct {
		Name  string `json:"name"`
		Types []struct {
			Key     string `json:"key"`
			Parent  string `json:"parent"`
			Items   string `json:"items"`
			Methods map[string]struct {
				Op       string          `json:"op"`
				TokenIn  string          `json:"tokenIn"`
				TokenOut string          `json:"tokenOut"`
				Defaults json.RawMessage `json:"defaults"`
			} `json:"methods"`
		} `json:"types"`
	} `json:"services"`
}

var (
	catalogOnce sync.Once
	catalogData catalogFile
)

func catalog() *catalogFile {
	catalogOnce.Do(func() {
		if err := json.Unmarshal(catalogJSON, &catalogData); err != nil {
			panic("pkg/aws/console/catalog.json: " + err.Error()) // generated and embedded, so this can't happen
		}
	})
	return &catalogData
}

// maxListPages bounds how far a count reads: 100 pages is far past what a
// local account holds.
const maxListPages = 100

// Summary is how many resources each service holds in a scope, for the
// overview and the service list: the top-level types of the catalog, counted
// through their list operations. A service that couldn't be counted has its
// error instead.
type Summary struct {
	Counts map[string]int    `json:"counts"`
	Errors map[string]string `json:"errors"`
}

// Summary counts what each service that's on holds in scope.
func (c *Console) Summary(ctx context.Context, scope Scope) Summary {
	out := Summary{Counts: map[string]int{}, Errors: map[string]string{}}
	var mu sync.Mutex
	var wg sync.WaitGroup
	for _, svc := range catalog().Services {
		if _, ok := c.Tables[svc.Name]; !ok {
			continue
		}
		wg.Add(1)
		go func() {
			defer wg.Done()
			n := 0
			for _, t := range svc.Types {
				list, ok := t.Methods["list"]
				if !ok || t.Parent != "" {
					continue
				}
				items, err := c.countList(ctx, scope, svc.Name, list.Op, t.Items, list.TokenIn, list.TokenOut, list.Defaults)
				if err != nil {
					mu.Lock()
					out.Errors[svc.Name] = err.Error()
					mu.Unlock()
					return
				}
				n += items
			}
			mu.Lock()
			out.Counts[svc.Name] = n
			mu.Unlock()
		}()
	}
	wg.Wait()
	return out
}

// countList reads every page of a list operation and counts its items.
func (c *Console) countList(ctx context.Context, scope Scope, service, op, items, tokenIn, tokenOut string, defaults json.RawMessage) (int, error) {
	in := map[string]any{}
	if len(defaults) > 0 {
		json.Unmarshal(defaults, &in)
	}
	total := 0
	for range maxListPages {
		body, _ := json.Marshal(in)
		raw, err := c.run(ctx, scope, service, op, body)
		if err != nil {
			return 0, err
		}
		var page map[string]json.RawMessage
		if json.Unmarshal(raw, &page) != nil {
			return total, nil
		}
		var list []json.RawMessage
		json.Unmarshal(page[items], &list)
		total += len(list)
		var next string
		if tokenOut != "" {
			json.Unmarshal(page[tokenOut], &next)
		}
		if next == "" || tokenIn == "" {
			return total, nil
		}
		in[tokenIn] = next
	}
	return total, nil
}
