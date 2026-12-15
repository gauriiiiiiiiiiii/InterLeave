// Package load sends traffic to BuggyShop, so that the proxy has something to
// record. Each request uses its own rows: the point is to see every code path
// once or more, not to hit the races.
package load

import (
	"context"
	"errors"
	"fmt"
	"io"
	"net/http"
	"strings"
	"sync"
)

// FirstRow and Rows describe the rows that seed.sql reserves for the load.
const (
	FirstRow = 1001
	Rows     = 1000
)

type endpoint struct {
	path string
	body func(n int) string
}

var endpoints = []endpoint{
	{"/coupons/redeem", func(n int) string { return fmt.Sprintf(`{"code":"LOAD-%d","user_id":%d}`, n, n) }},
	{"/wallet/transfer", func(n int) string { return fmt.Sprintf(`{"from":%d,"to":%d,"amount":1}`, n, n+1) }},
	{"/cart/checkout", func(n int) string { return fmt.Sprintf(`{"product_id":%d,"user_id":%d}`, n, n) }},
	{"/oncall/leave", func(n int) string { return fmt.Sprintf(`{"doctor_id":%d,"shift_id":%d}`, 2*n, n) }},
	{"/signup", func(n int) string { return fmt.Sprintf(`{"username":"user-%d"}`, n) }},
	{"/refund", func(n int) string { return fmt.Sprintf(`{"order_id":%d}`, n) }},
}

// Run calls every endpoint of every version count times, with the given number
// of requests in flight. Versions use different rows. It fails if any response
// is not 200.
func Run(ctx context.Context, baseURL string, versions []string, count, parallel int) error {
	if count*len(versions) > Rows {
		return fmt.Errorf("at most %d requests per endpoint fit the seed data", Rows/len(versions))
	}
	slots := make(chan struct{}, parallel)
	var wg sync.WaitGroup
	var mu sync.Mutex
	var failures []error
	for v, version := range versions {
		for i := range count {
			for _, e := range endpoints {
				slots <- struct{}{}
				wg.Go(func() {
					defer func() { <-slots }()
					if err := post(ctx, baseURL+"/"+version+e.path, e.body(FirstRow+v*count+i)); err != nil {
						mu.Lock()
						failures = append(failures, err)
						mu.Unlock()
					}
				})
			}
		}
	}
	wg.Wait()
	return errors.Join(failures...)
}

func post(ctx context.Context, url, body string) error {
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, url, strings.NewReader(body))
	if err != nil {
		return err
	}
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		return err
	}
	defer resp.Body.Close()
	answer, _ := io.ReadAll(resp.Body)
	if resp.StatusCode != http.StatusOK {
		return fmt.Errorf("%s %s: %s: %s", url, body, resp.Status, answer)
	}
	return nil
}
