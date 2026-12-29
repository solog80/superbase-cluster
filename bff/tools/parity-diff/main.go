package main

import (
	"encoding/json"
	"flag"
	"fmt"
	"io"
	"net/http"
	"os"
	"sort"
	"strings"
	"time"
)

type probe struct {
	name string
	path string
}

func main() {
	dartBase := flag.String("dart", "http://127.0.0.1:8080", "Dart BFF base URL")
	goBase := flag.String("go", "http://127.0.0.1:8089", "Go BFF base URL")
	flag.Parse()

	now := time.Now().UTC()
	from := time.Date(now.Year(), now.Month(), now.Day(), 0, 0, 0, 0, time.UTC).Format(time.RFC3339)
	to := time.Date(now.Year(), now.Month(), now.Day()+1, 0, 0, 0, 0, time.UTC).Format(time.RFC3339)

	probes := []probe{
		{name: "healthz", path: "/healthz"},
		{name: "catalog", path: "/api/v1/bff/ondemand/catalog"},
		{name: "epg-window", path: fmt.Sprintf("/api/v1/bff/epg?from=%s&to=%s", from, to)},
		{name: "epg-legacy", path: "/api/v1/bff/epg"},
		{name: "ads", path: "/api/v1/bff/ads"},
		{name: "events-active", path: "/api/v1/bff/redis/get/events:active"},
		{name: "news-articles", path: "/api/v1/bff/news/articles?limit=5&offset=0"},
		{name: "news-menu", path: "/api/v1/bff/news/menu"},
		{name: "bible-chapter", path: "/api/v1/bff/bible/chapter?version=en-kjv&book=john&chapter=3"},
		{name: "bible-compare", path: "/api/v1/bff/bible/compare?version1=lg-olcb&version2=en-kjv&book=john&chapter=3"},
		{name: "chat", path: "/api/v1/bff/chat?roomId=salt_tv_one&limit=5"},
		{name: "stream-tv1", path: "/api/v1/bff/streams/salt_tv_1"},
		{name: "stream-tv2", path: "/api/v1/bff/streams/salt_tv_2"},
	}

	client := &http.Client{Timeout: 12 * time.Second}
	failures := 0

	for _, p := range probes {
		dStatus, dCC, dBody, dErr := fetch(client, strings.TrimRight(*dartBase, "/")+p.path)
		gStatus, gCC, gBody, gErr := fetch(client, strings.TrimRight(*goBase, "/")+p.path)

		if dErr != nil || gErr != nil {
			fmt.Printf("FAIL %-14s dart_err=%v go_err=%v\n", p.name, dErr, gErr)
			failures++
			continue
		}

		diffs := compare(dStatus, gStatus, dCC, gCC, dBody, gBody)
		if len(diffs) > 0 {
			fmt.Printf("FAIL %-14s %s\n", p.name, strings.Join(diffs, "; "))
			failures++
		} else {
			fmt.Printf("PASS %-14s status=%d cc=%q\n", p.name, gStatus, gCC)
		}
	}

	if failures > 0 {
		fmt.Printf("\n%d probe(s) differed.\n", failures)
		os.Exit(1)
	}
	fmt.Println("\nAll Wave 1 + Wave 2 parity probes matched.")
}

func fetch(client *http.Client, target string) (int, string, []byte, error) {
	resp, err := client.Get(target)
	if err != nil {
		return 0, "", nil, err
	}
	defer resp.Body.Close()
	body, err := io.ReadAll(resp.Body)
	return resp.StatusCode, resp.Header.Get("Cache-Control"), body, err
}

func compare(dStatus, gStatus int, dCC, gCC string, dBody, gBody []byte) []string {
	var diffs []string
	if dStatus != gStatus {
		diffs = append(diffs, fmt.Sprintf("status dart=%d go=%d", dStatus, gStatus))
	}
	if dCC != gCC {
		diffs = append(diffs, fmt.Sprintf("cache-control dart=%q go=%q", dCC, gCC))
	}

	var dm, gm map[string]any
	dOK := json.Unmarshal(dBody, &dm) == nil
	gOK := json.Unmarshal(gBody, &gm) == nil
	if dOK != gOK {
		diffs = append(diffs, fmt.Sprintf("json_valid dart=%v go=%v", dOK, gOK))
		return diffs
	}
	if !dOK {
		return diffs
	}

	// Compare top-level keys (ignore Go's extra "runtime" field in /healthz).
	dk := sortedKeys(dm, "runtime")
	gk := sortedKeys(gm, "runtime")
	if strings.Join(dk, ",") != strings.Join(gk, ",") {
		diffs = append(diffs, fmt.Sprintf("keys dart=[%s] go=[%s]", strings.Join(dk, ","), strings.Join(gk, ",")))
	}
	return diffs
}

func sortedKeys(m map[string]any, ignore string) []string {
	keys := make([]string, 0, len(m))
	for k := range m {
		if k == ignore {
			continue
		}
		keys = append(keys, k)
	}
	sort.Strings(keys)
	return keys
}
