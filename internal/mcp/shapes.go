package mcp

import (
	_ "embed"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"maps"
	"net/url"
	"slices"
	"strconv"
	"strings"
	"unicode/utf8"
)

// The results have the shapes of Apify's own MCP server, so that a client or a
// prompt made for that one works here too. Its schemas are copied from
// https://github.com/apify/apify-mcp-server at c55640db0aed2e3b908274f408ce61026bb00e42.
//
//go:embed upstream/output_schemas.json
var upstreamSchemas []byte

// outputSchemas returns the schema of each tool's structured data.
func outputSchemas() map[string]object {
	var all map[string]object
	if err := json.Unmarshal(upstreamSchemas, &all); err != nil {
		panic(err) // the file is embedded at build time
	}
	for _, name := range []string{"call-actor", "get-actor-run", "abort-actor-run"} {
		if p, ok := all[name]["properties"].(object); ok {
			maps.Copy(p, object{
				"usageTotalUsd":          typed("number", "What the run has cost so far, in USD."),
				"defaultDatasetId":       text("The same as storages.datasets.default.id."),
				"defaultKeyValueStoreId": text("The same as storages.keyValueStores.default.id."),
				"fromCache":              typed("boolean", "True for the shared result of an equal call, which costs nothing."),
			})
		}
	}
	return all
}

// told makes a result with the two sentences that go with most shapes. The
// text repeats the data for clients that read only that.
func told(v object, summary, next string, more ...object) object {
	v["summary"] = summary
	words := summary
	if next != "" {
		v["nextStep"] = next
		words += "\n" + next
	}
	content := append([]object{{"type": "text", "text": compact(v)}}, more...)
	return object{"content": append(content, object{"type": "text", "text": words}), "structuredContent": v}
}

func number(v any) int {
	n, ok := v.(json.Number)
	if !ok {
		return 0
	}
	i, _ := strconv.Atoi(n.String())
	return i
}

func shapeRun(_ *arguments, r *response) (object, error) {
	all, err := data(r)
	if err != nil {
		return nil, err
	}
	id, _ := all["id"].(string)
	status, _ := all["status"].(string)
	dataset, _ := all["defaultDatasetId"].(string)
	store, _ := all["defaultKeyValueStoreId"].(string)
	storages := object{}
	if dataset != "" {
		storages["datasets"] = object{"default": object{"id": dataset}}
	}
	if store != "" {
		storages["keyValueStores"] = object{"default": object{"id": store}}
	}
	v := object{"runId": id, "actorId": all["actId"], "status": status, "storages": storages}
	for _, k := range []string{"statusMessage", "startedAt", "finishedAt", "exitCode", "usageTotalUsd", "defaultDatasetId", "defaultKeyValueStoreId"} {
		if all[k] != nil {
			v[k] = all[k]
		}
	}
	if stats, ok := all["stats"].(object); ok {
		keep := object{}
		for _, k := range []string{"runTimeSecs", "computeUnits", "memMaxBytes"} {
			if n, ok := stats[k].(json.Number); ok {
				keep[k] = n
			}
		}
		if len(keep) > 0 {
			v["stats"] = keep
		}
	}
	read := "Use get-dataset-items with datasetId=" + dataset + " and limit (for example 20) to fetch items."
	summary, next := "The run ended with the status "+status+".", "Use get-actor-run-log with runId="+id+" to see why. "+read
	switch status {
	case "SUCCEEDED":
		summary, next = "The run succeeded.", read
	case "READY", "RUNNING":
		summary, next = "The run goes on.", "Use get-actor-run with runId="+id+" to wait for its end."
	case "ABORTING", "TIMING-OUT":
		summary, next = "The run is being stopped.", "Use get-actor-run with runId="+id+" to wait for its end."
	}
	if r.header.Get("X-Apify-Proxy-Cache") == "HIT" {
		v["fromCache"] = true
		summary += " This is the shared result of an equal call and costs nothing."
	}
	return told(v, summary, next), nil
}

func shapeRunList(_ *arguments, r *response) (object, error) {
	v, err := data(r)
	if err != nil {
		return nil, err
	}
	return result(v, compact(v)), nil
}

func shapeLog(a *arguments, r *response) (object, error) {
	n := 10
	if a.Lines != nil {
		n = min(max(*a.Lines, 1), 1000)
	}
	lines := strings.Split(strings.TrimRight(strings.ToValidUTF8(r.body.String(), ""), "\n"), "\n")
	log := strings.Join(lines[max(0, len(lines)-n):], "\n")
	return result(object{"log": log}, log), nil
}

func shapeStorageList(tool, noun, one string) func(*arguments, *response) (object, error) {
	return func(a *arguments, r *response) (object, error) {
		v, err := data(r)
		if err != nil {
			return nil, err
		}
		if a.Unnamed {
			return pageOfStorages(v, tool, noun, one), nil
		}
		return pageOfStorages(v, tool, "named "+noun, one), nil
	}
}

func pageOfStorages(v object, tool, noun, one string) object {
	count, total, offset := number(v["count"]), number(v["total"]), number(v["offset"])
	next := one
	switch {
	case offset+count < total && count > 0:
		next = fmt.Sprintf("Call %s again with offset=%d to fetch the next page.", tool, offset+count)
	case count == 0 && strings.HasPrefix(noun, "named "):
		next = "Call " + tool + " with unnamed=true to see the storages of runs too."
	}
	return told(v, fmt.Sprintf("Listed %d of %d %s.", count, total, noun), next)
}

// without returns a storage object without what only its owner at Apify should
// have, and without the part that would fill the answer.
func without(v object, keys ...string) object {
	for _, k := range append(keys, "urlSigningSecretKey") {
		delete(v, k)
	}
	return v
}

func named(v object) string {
	if s, _ := v["name"].(string); s != "" {
		return s
	}
	s, _ := v["id"].(string)
	return s
}

func shapeDataset(_ *arguments, r *response) (object, error) {
	v, err := data(r)
	if err != nil {
		return nil, err
	}
	without(v, "schema")
	summary := fmt.Sprintf("Dataset '%s' has %d items", named(v), number(v["itemCount"]))
	if all, ok := v["fields"].([]any); ok {
		fields := topFields(all)
		v["fields"] = fields
		summary += fmt.Sprintf(", %d fields", len(fields))
	} else {
		delete(v, "fields")
	}
	return told(v, summary+".", fmt.Sprintf("Use get-dataset-items with datasetId=%v and limit (for example 20) to fetch items.", v["id"])), nil
}

// topFields turns Apify's field list into paths that the fields argument takes:
// "a/b" becomes "a.b", and everything inside an array becomes the array itself.
func topFields(all []any) []string {
	out := []string{}
	for _, f := range all {
		s, _ := f.(string)
		path := strings.Split(strings.ReplaceAll(s, "/", "."), ".")
		if i := slices.IndexFunc(path, func(p string) bool { _, err := strconv.ParseUint(p, 10, 64); return err == nil }); i >= 0 {
			path = path[:min(i, 1)]
		}
		if s = strings.Join(path, "."); s != "" && !slices.Contains(out, s) {
			out = append(out, s)
		}
	}
	return out
}

func shapeItems(a *arguments, r *response) (object, error) {
	items := []json.RawMessage{}
	if err := json.Unmarshal(r.body.Bytes(), &items); err != nil || items == nil {
		return nil, errors.New("the items are not a JSON list")
	}
	page := func(header string, fallback int) int {
		if n, err := strconv.Atoi(r.header.Get("X-Apify-Pagination-" + header)); err == nil {
			return n
		}
		return fallback
	}
	asked := func(n json.Number, fallback int) int {
		if i, err := strconv.Atoi(n.String()); err == nil {
			return i
		}
		return fallback
	}
	count := len(items)
	offset, limit := page("Offset", asked(a.Offset, 0)), page("Limit", asked(a.Limit, 20))
	total := page("Total", offset+count)
	// Clean leaves out items, but the offset counts all of them.
	passed := max(count, page("Count", count))
	if a.Clean {
		passed = max(passed, limit)
	}
	v := object{"datasetId": a.Dataset, "items": items, "itemCount": count, "totalItemCount": total, "offset": offset, "limit": limit}
	switch {
	case count == 0 && offset > 0 && offset >= total:
		return told(v, "No items at this offset: it is past the end of the dataset.", "Call get-dataset-items with a lower offset."), nil
	case offset+passed < total:
		return told(v, "Fetched one page; more items remain.", "Call get-dataset-items again with offset increased by limit to fetch the next page."), nil
	}
	return told(v, "Fetched the last page; no more items remain.", "Use get-dataset with datasetId="+a.Dataset+" to see the size and the fields of the dataset."), nil
}

func shapeStore(_ *arguments, r *response) (object, error) {
	v, err := data(r)
	if err != nil {
		return nil, err
	}
	without(v)
	return told(v, "Key-value store '"+named(v)+"'.", fmt.Sprintf("Use get-key-value-store-keys with keyValueStoreId=%v to list its keys.", v["id"])), nil
}

func shapeKeys(a *arguments, r *response) (object, error) {
	all, err := data(r)
	if err != nil {
		return nil, err
	}
	keys := []object{}
	list, _ := all["items"].([]any)
	for _, k := range list {
		if k, ok := k.(object); ok {
			keys = append(keys, object{"key": k["key"], "size": k["size"]})
		}
	}
	more, _ := all["isTruncated"].(bool)
	v := object{"keyValueStoreId": a.Store, "items": keys, "count": len(keys), "isTruncated": more, "nextExclusiveStartKey": nil}
	summary, next := fmt.Sprintf("Listed %d keys.", len(keys)), "Use get-key-value-store with keyValueStoreId="+a.Store+" to see the store."
	if len(keys) > 0 {
		next = fmt.Sprintf("Use get-key-value-store-record with keyValueStoreId=%s and recordKey=%v to read a record.", a.Store, keys[0]["key"])
	}
	if more {
		v["nextExclusiveStartKey"] = all["nextExclusiveStartKey"]
		summary = fmt.Sprintf("Listed %d keys (more available).", len(keys))
		next = fmt.Sprintf("Call get-key-value-store-keys again with exclusiveStartKey=%v to fetch the next page.", all["nextExclusiveStartKey"])
	}
	return told(v, summary, next), nil
}

// shapeRecord returns a record. What JSON cannot hold goes into a content block
// of its own, and the structured data describes it.
func (s *Server) shapeRecord(a *arguments, r *response) (object, error) {
	full := r.header.Get("Content-Type")
	kind, _, _ := strings.Cut(full, ";")
	kind = strings.ToLower(strings.TrimSpace(kind))
	b := r.body.Bytes()
	v := object{"keyValueStoreId": a.Store, "key": a.Key}
	about := fmt.Sprintf("%d bytes", len(b))
	if kind != "" {
		v["contentType"] = full
		about = "contentType=" + full + ", " + about
	} else {
		kind = "application/octet-stream"
	}
	summary := "Read '" + a.Key + "' (" + about + ")."
	media, _, _ := strings.Cut(kind, "/")
	switch {
	case (kind == "application/json" || strings.HasSuffix(kind, "+json")) && json.Valid(b):
		v["value"] = json.RawMessage(b)
		return told(v, summary, ""), nil
	case media != "image" && media != "audio" && utf8.Valid(b):
		v["value"] = string(b)
		return told(v, summary, ""), nil
	}
	v["value"] = fmt.Sprintf("<binary %s, %d bytes>", kind, len(b))
	encoded := base64.StdEncoding.EncodeToString(b)
	block := object{"type": media, "mimeType": kind, "data": encoded}
	if media != "image" && media != "audio" {
		uri := s.PublicURL + "/v2/key-value-stores/" + url.PathEscape(a.Store) + "/records/" + url.PathEscape(a.Key)
		block = object{"type": "resource", "resource": object{"uri": uri, "mimeType": kind, "blob": encoded}}
	}
	return told(v, summary, "", block), nil
}

func missingRecord(a *arguments) object {
	return told(object{"keyValueStoreId": a.Store, "key": a.Key, "value": nil}, "No record named '"+a.Key+"' in this store.", "")
}
