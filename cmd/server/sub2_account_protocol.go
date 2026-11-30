package main

import (
	"bytes"
	"encoding/json"
	"errors"
	"math"
	"strconv"
	"time"
)

type sub2PageMeta struct {
	Page, Pages, Total *int
	PageSize           *int `json:"page_size"`
}

type sub2PageProgress struct {
	total, pages, size, count int
	lastID                    int64
}

// Validation is pure: a rejected page cannot advance either reader's cursor.
func validateSub2Page(meta sub2PageMeta, ids []int64, requestedPage int, previous sub2PageProgress, allowLegacySinglePage bool) (sub2PageProgress, bool, error) {
	fail := func(code string) (sub2PageProgress, bool, error) { return previous, false, errors.New(code) }
	if requestedPage < 1 || meta.Total == nil || *meta.Total < 0 || ids == nil {
		return fail("pagination_invalid")
	}
	total, size := *meta.Total, 100
	if meta.PageSize != nil {
		size = *meta.PageSize
	}
	if size < 1 || size > 100 {
		return fail("pagination_invalid")
	}
	if allowLegacySinglePage && requestedPage == 1 && total == len(ids) && total <= size {
		one := 1
		if meta.Page == nil {
			meta.Page = &one
		}
		if meta.Pages == nil {
			meta.Pages = &one
		}
	}
	if meta.Page == nil || *meta.Page != requestedPage || meta.Pages == nil || *meta.Pages < 0 {
		return fail("pagination_invalid")
	}
	pages := *meta.Pages
	if total == 0 && (requestedPage != 1 || pages > 1) ||
		total > 0 && (pages != 1+(total-1)/size || requestedPage > pages) {
		return fail("pagination_invalid")
	}
	if requestedPage > 1 && (previous.total != total || previous.pages != pages || previous.size != size) {
		return fail("inventory_drift")
	}
	if previous.count > total || len(ids) != min(size, total-previous.count) {
		return fail("page_incomplete")
	}
	last := previous.lastID
	for _, id := range ids {
		if id <= last {
			return fail("inventory_drift")
		}
		last = id
	}
	return sub2PageProgress{total: total, pages: pages, size: size, count: previous.count + len(ids), lastID: last}, requestedPage >= pages, nil
}

// Account identifiers must never round through float64. Safe small float64s
// remain accepted for existing in-process DTOs and fixtures.
func sub2AccountID(value any) (int64, bool) {
	var n int64
	var decimal string
	switch v := value.(type) {
	case int64:
		n = v
	case int:
		n = int64(v)
	case float64:
		if v < 1 || v > 1<<53-1 || math.Trunc(v) != v || math.IsNaN(v) {
			return 0, false
		}
		n = int64(v)
	case json.Number:
		decimal = string(v)
	case string:
		decimal = v
	default:
		return 0, false
	}
	if decimal != "" {
		for _, ch := range decimal {
			if ch < '0' || ch > '9' {
				return 0, false
			}
		}
		var err error
		n, err = strconv.ParseInt(decimal, 10, 64)
		if err != nil {
			return 0, false
		}
	}
	return n, n > 0
}

func sub2PauseReceiptStamp(before, receipt map[string]any, expectedID int64) string {
	id, valid := sub2AccountID(receipt["id"])
	scheduled, known := boolField(receipt, "schedulable")
	oldStamp, _ := before["updated_at"].(string)
	newStamp, _ := receipt["updated_at"].(string)
	oldTime, oldErr := time.Parse(time.RFC3339Nano, oldStamp)
	newTime, newErr := time.Parse(time.RFC3339Nano, newStamp)
	if valid && id == expectedID && known && !scheduled && oldErr == nil && newErr == nil && newTime.After(oldTime) {
		return newStamp
	}
	return ""
}

// Preserve only account ID fields as JSON numbers; nested credentials, route
// IDs and all other fields keep their existing decoding and map interfaces.
func unmarshalSub2Account(data []byte, out *map[string]any) error {
	var account map[string]any
	if err := json.Unmarshal(data, &account); err != nil {
		return err
	}
	var fields map[string]json.RawMessage
	if err := json.Unmarshal(data, &fields); err != nil {
		return err
	}
	for _, key := range []string{"id", "parent_account_id"} {
		if raw, exists := fields[key]; exists {
			decoder := json.NewDecoder(bytes.NewReader(raw))
			decoder.UseNumber()
			var value any
			if err := decoder.Decode(&value); err != nil {
				return err
			}
			account[key] = value
		}
	}
	*out = account
	return nil
}

func (p *sub2ListResponse) UnmarshalJSON(data []byte) error {
	var raw struct {
		sub2PageMeta
		Items []json.RawMessage `json:"items"`
	}
	if err := json.Unmarshal(data, &raw); err != nil {
		return err
	}
	p.sub2PageMeta = raw.sub2PageMeta
	p.Items = nil
	if raw.Items != nil {
		p.Items = make([]map[string]any, len(raw.Items))
		for i, row := range raw.Items {
			if err := unmarshalSub2Account(row, &p.Items[i]); err != nil {
				return err
			}
		}
	}
	return nil
}
