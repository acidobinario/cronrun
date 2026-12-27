package main

import (
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"os"
	"time"
)

var nagerURL = "https://date.nager.at/api/v3/PublicHolidays/%d/%s"

const holidayTTL = 30 * 24 * time.Hour

type holidayEntry struct {
	Dates   []string          `json:"dates"`
	Names   map[string]string `json:"names,omitempty"`
	Fetched string            `json:"fetched"`
}

var holidayClient = &http.Client{Timeout: 15 * time.Second}

func HolidayDates(year int) map[string]bool {
	if C().Country == "" {
		warnOnce("no-country", "no country set, holidays not skipped")
		return nil
	}
	key := fmt.Sprintf("%s:%d", C().Country, year)
	var cache map[string]holidayEntry
	if err := readJSON(HolidaysFile, &cache); err != nil && !errors.Is(err, os.ErrNotExist) {
		warn("bad %s: %v", HolidaysFile, err)
	}
	if cache == nil {
		cache = map[string]holidayEntry{}
	}
	entry, ok := cache[key]
	if ok && fresh(entry.Fetched) {
		return toSet(entry.Dates)
	}
	dates, names, err := fetchHolidays(year)
	if err != nil {
		if ok {
			warn("holidays %s %d fetch failed, using stale cache: %v", C().Country, year, err)
			return toSet(entry.Dates)
		}
		warn("no holidays known for %s %d: %v", C().Country, year, err)
		return nil
	}
	cache[key] = holidayEntry{Dates: dates, Names: names, Fetched: time.Now().Format("2006-01-02")}
	writeJSON(HolidaysFile, cache, 0o644)
	return toSet(dates)
}

func HolidayNames(year int) map[string]string {
	key := fmt.Sprintf("%s:%d", C().Country, year)
	var cache map[string]holidayEntry
	if err := readJSON(HolidaysFile, &cache); err != nil {
		return nil
	}
	if entry, ok := cache[key]; ok {
		return entry.Names
	}
	return nil
}

func fetchHolidays(year int) ([]string, map[string]string, error) {
	resp, err := holidayClient.Get(fmt.Sprintf(nagerURL, year, C().Country))
	if err != nil {
		return nil, nil, err
	}
	defer resp.Body.Close()
	if resp.StatusCode == http.StatusNotFound {
		warnOnce("nager-404-"+C().Country, "nager.date has no holiday data for country %q", C().Country)
		return []string{}, map[string]string{}, nil
	}
	if resp.StatusCode != http.StatusOK {
		return nil, nil, fmt.Errorf("status %s", resp.Status)
	}
	var items []struct {
		Date      string `json:"date"`
		LocalName string `json:"localName"`
	}
	if err := json.NewDecoder(resp.Body).Decode(&items); err != nil {
		return nil, nil, err
	}
	seen := map[string]bool{}
	names := map[string]string{}
	var dates []string
	for _, it := range items {
		if !seen[it.Date] {
			seen[it.Date] = true
			dates = append(dates, it.Date)
		}
		names[it.Date] = it.LocalName
	}
	sortStrings(dates)
	return dates, names, nil
}

func fresh(fetched string) bool {
	t, err := time.Parse("2006-01-02", fetched)
	return err == nil && t.After(time.Now().Add(-holidayTTL))
}

func toSet(list []string) map[string]bool {
	out := make(map[string]bool, len(list))
	for _, s := range list {
		out[s] = true
	}
	return out
}
