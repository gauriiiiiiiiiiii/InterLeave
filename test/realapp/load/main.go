// Command load runs the main flows of Redmine through its REST API and web
// pages. It stops at the first response that is not a success.
package main

import (
	"bytes"
	"encoding/json"
	"flag"
	"fmt"
	"io"
	"log"
	"net/http"
	"sync"
)

type client struct{ url string }

// call sends a JSON request as admin and decodes the response into a map.
func (c client) call(method, path string, body any) (map[string]any, error) {
	var data []byte
	if body != nil {
		data, _ = json.Marshal(body)
	}
	req, err := http.NewRequest(method, c.url+path, bytes.NewReader(data))
	if err != nil {
		return nil, err
	}
	req.SetBasicAuth("admin", "admin")
	req.Header.Set("Content-Type", "application/json")
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		return nil, err
	}
	defer resp.Body.Close()
	answer, _ := io.ReadAll(resp.Body)
	if resp.StatusCode >= 300 {
		return nil, fmt.Errorf("%s %s: %s: %.300s", method, path, resp.Status, answer)
	}
	var out map[string]any
	json.Unmarshal(answer, &out) // pages and empty answers are not JSON
	return out, nil
}

func (c client) create(path, kind string, fields map[string]any) (int, error) {
	out, err := c.call("POST", path, map[string]any{kind: fields})
	if err != nil {
		return 0, err
	}
	object, _ := out[kind].(map[string]any)
	id, _ := object["id"].(float64)
	return int(id), nil
}

type object = map[string]any

// flow is what one user does: set up a project, then work on an issue.
func flow(c client, n int) error {
	key := fmt.Sprintf("p%d", n)
	project, err := c.create("/projects.json", "project", object{"name": key, "identifier": key, "enabled_module_names": []string{"issue_tracking", "time_tracking", "wiki", "news"}})
	if err != nil {
		return err
	}
	user, err := c.create("/users.json", "user", object{"login": "user-" + key, "firstname": "U", "lastname": key, "mail": key + "@example.com", "password": "secret-password"})
	if err != nil {
		return err
	}
	version, err := c.create("/projects/"+key+"/versions.json", "version", object{"name": "1.0"})
	if err != nil {
		return err
	}
	issue, err := c.create("/issues.json", "issue", object{"project_id": project, "tracker_id": 1, "subject": "first", "fixed_version_id": version})
	if err != nil {
		return err
	}
	child, err := c.create("/issues.json", "issue", object{"project_id": project, "tracker_id": 1, "subject": "child", "parent_issue_id": issue})
	if err != nil {
		return err
	}
	other, err := c.create("/issues.json", "issue", object{"project_id": project, "tracker_id": 1, "subject": "other"})
	if err != nil {
		return err
	}
	steps := []struct {
		method, path string
		body         any
	}{
		{"POST", "/projects/" + key + "/memberships.json", object{"membership": object{"user_id": user, "role_ids": []int{3}}}},
		{"PUT", fmt.Sprintf("/issues/%d.json", issue), object{"issue": object{"assigned_to_id": user, "notes": "take it", "done_ratio": 10}}},
		{"PUT", fmt.Sprintf("/issues/%d.json", child), object{"issue": object{"status_id": 2, "done_ratio": 50}}},
		{"POST", fmt.Sprintf("/issues/%d/relations.json", issue), object{"relation": object{"issue_to_id": other, "relation_type": "relates"}}},
		{"POST", fmt.Sprintf("/issues/%d/watchers.json", issue), object{"user_id": user}},
		{"POST", "/time_entries.json", object{"time_entry": object{"issue_id": issue, "hours": 1.5, "activity_id": 9}}},
		{"PUT", "/projects/" + key + "/wiki/Start.json", object{"wiki_page": object{"text": "one"}}},
		{"PUT", "/projects/" + key + "/wiki/Start.json", object{"wiki_page": object{"text": "two"}}},
		{"POST", "/projects/" + key + "/news.json", object{"news": object{"title": "hello", "description": "world"}}},
		{"PUT", "/projects/" + key + ".json", object{"project": object{"description": "changed"}}},
		{"GET", fmt.Sprintf("/issues/%d.json?include=journals,relations,children,watchers", issue), nil},
		{"GET", "/issues.json?sort=updated_on:desc&limit=25", nil},
		{"GET", "/projects.json", nil},
		{"GET", "/projects/" + key, nil},
		{"GET", "/projects/" + key + "/issues", nil},
		{"GET", fmt.Sprintf("/issues/%d", issue), nil},
		{"GET", "/projects/" + key + "/activity", nil},
		{"GET", "/search?q=first", nil},
		{"DELETE", fmt.Sprintf("/issues/%d.json", other), nil},
	}
	for _, s := range steps {
		if _, err := c.call(s.method, s.path, s.body); err != nil {
			return err
		}
	}
	return nil
}

func main() {
	url := flag.String("url", "http://localhost:8091", "base URL of Redmine")
	flows := flag.Int("flows", 20, "how often to run the flow")
	parallel := flag.Int("parallel", 2, "flows at a time")
	flag.Parse()
	c := client{*url}
	numbers := make(chan int)
	var wg sync.WaitGroup
	for range *parallel {
		wg.Go(func() {
			for n := range numbers {
				if err := flow(c, n); err != nil {
					log.Fatal(err)
				}
			}
		})
	}
	for n := range *flows {
		numbers <- n + 1
	}
	close(numbers)
	wg.Wait()
	log.Printf("%d flows done, all requests succeeded", *flows)
}
