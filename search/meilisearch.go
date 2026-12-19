package search

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"sort"
	"strings"
	"sync"
	"time"
	"unicode/utf8"

	"github.com/jimmitjoo/tjo/httpclient"
)

const (
	defaultMeiliTimeout     = 10 * time.Second
	defaultMeiliTaskTimeout = 10 * time.Second
	defaultMeiliPollDelay   = 25 * time.Millisecond
)

// Meilisearch implements Driver against a Meilisearch HTTP server using only
// the standard library and tjo's httpclient package.
type Meilisearch struct {
	baseURL      string
	apiKey       string
	client       *http.Client
	waitForTasks bool
	taskTimeout  time.Duration
	pollDelay    time.Duration

	mu          sync.Mutex
	filterMu    sync.Mutex
	filterables map[string]map[string]bool
}

// MeilisearchOption configures NewMeilisearch.
type MeilisearchOption func(*Meilisearch)

// WithMeilisearchHTTPClient overrides the *http.Client used for requests.
func WithMeilisearchHTTPClient(c *http.Client) MeilisearchOption {
	return func(m *Meilisearch) {
		if c != nil {
			m.client = c
		}
	}
}

// WithMeilisearchAsync returns from Index and Delete as soon as Meilisearch
// enqueues the task instead of waiting for the task to succeed. By default,
// Index and Delete wait so queued indexing jobs observe indexing failures and
// writes are immediately searchable.
func WithMeilisearchAsync() MeilisearchOption {
	return func(m *Meilisearch) { m.waitForTasks = false }
}

// WithMeilisearchTaskTimeout sets how long Index and Delete wait for a
// Meilisearch task to finish when synchronous waiting is enabled (default 10s).
func WithMeilisearchTaskTimeout(d time.Duration) MeilisearchOption {
	return func(m *Meilisearch) {
		if d > 0 {
			m.taskTimeout = d
		}
	}
}

// NewMeilisearch creates a Driver targeting a Meilisearch server at baseURL.
// apiKey may be empty when talking to a local unauthenticated instance.
func NewMeilisearch(baseURL, apiKey string, opts ...MeilisearchOption) (*Meilisearch, error) {
	baseURL = strings.TrimRight(strings.TrimSpace(baseURL), "/")
	if baseURL == "" {
		return nil, errors.New("search: Meilisearch requires a non-empty baseURL")
	}
	u, err := url.Parse(baseURL)
	if err != nil || (u.Scheme != "http" && u.Scheme != "https") || u.Host == "" {
		return nil, fmt.Errorf("search: invalid Meilisearch baseURL %q", baseURL)
	}
	m := &Meilisearch{
		baseURL:      baseURL,
		apiKey:       apiKey,
		waitForTasks: true,
		taskTimeout:  defaultMeiliTaskTimeout,
		pollDelay:    defaultMeiliPollDelay,
		filterables:  map[string]map[string]bool{},
	}
	for _, opt := range opts {
		if opt != nil {
			opt(m)
		}
	}
	if m.client == nil {
		m.client = httpclient.New(
			httpclient.WithTimeout(defaultMeiliTimeout),
			httpclient.WithRetries(0),
		)
	}
	return m, nil
}

type meiliDoc struct {
	ID         string            `json:"id"`
	Title      string            `json:"title"`
	Body       string            `json:"body"`
	Attributes map[string]string `json:"attributes,omitempty"`
}

type meiliTaskRef struct {
	TaskUID *int64 `json:"taskUid"`
}

type meiliTaskStatus struct {
	UID    int64  `json:"uid"`
	Status string `json:"status"`
	Error  *struct {
		Message string `json:"message"`
		Code    string `json:"code"`
	} `json:"error"`
}

type meiliErrorBody struct {
	Message string `json:"message"`
	Code    string `json:"code"`
}

// Index upserts documents into the named Meilisearch index and ensures any
// attribute keys present on the documents are registered as filterable.
func (m *Meilisearch) Index(ctx context.Context, index string, docs ...Document) error {
	if err := validateIndexName(index); err != nil {
		return err
	}
	if len(docs) == 0 {
		return nil
	}

	payload := make([]meiliDoc, len(docs))
	newKeys := map[string]bool{}
	for i, rawDoc := range docs {
		if err := validateDocument(rawDoc); err != nil {
			return err
		}
		doc := normalizeDocument(rawDoc)
		payload[i] = meiliDoc{
			ID:         doc.ID,
			Title:      doc.Title,
			Body:       doc.Body,
			Attributes: doc.Attributes,
		}
		for k := range doc.Attributes {
			newKeys[k] = true
		}
	}

	var ref meiliTaskRef
	if err := m.doJSON(ctx, http.MethodPost,
		"/indexes/"+url.PathEscape(index)+"/documents?primaryKey=id",
		payload, &ref); err != nil {
		return err
	}
	if m.waitForTasks && ref.TaskUID != nil {
		if err := m.waitTask(ctx, *ref.TaskUID); err != nil {
			return err
		}
	}

	if len(newKeys) > 0 {
		if err := m.ensureFilterables(ctx, index, newKeys); err != nil {
			return err
		}
	}
	return nil
}

func (m *Meilisearch) ensureFilterables(ctx context.Context, index string, keys map[string]bool) error {
	if m.knowsFilterable(index, keys) {
		return nil
	}

	// One read-merge-write at a time in this process, so concurrent Index
	// calls with distinct new keys do not overwrite each other.
	m.filterMu.Lock()
	defer m.filterMu.Unlock()
	if m.knowsFilterable(index, keys) {
		return nil
	}

	// Meilisearch replaces the whole setting on PUT, so it is read right
	// before every write and written back with every entry it had. Reading
	// it once per process and writing back that copy lost what another
	// instance had added since, and decoding it as strings failed on the
	// object rules of v1.14 (#378).
	path := "/indexes/" + url.PathEscape(index) + "/settings/filterable-attributes"
	var setting []json.RawMessage
	if err := m.doJSON(ctx, http.MethodGet, path, nil, &setting); err != nil && !isMeiliIndexNotFound(err) {
		return err
	}
	patterns := filterablePatterns(setting)

	var add []string
	for k := range keys {
		if !coveredBy(patterns, "attributes."+k) {
			add = append(add, k)
		}
	}
	if len(add) > 0 {
		sort.Strings(add)
		for _, k := range add {
			entry, err := json.Marshal("attributes." + k)
			if err != nil {
				return err
			}
			// After what is there, so a rule someone set first still wins.
			setting = append(setting, entry)
		}
		var ref meiliTaskRef
		if err := m.doJSON(ctx, http.MethodPut, path, setting, &ref); err != nil {
			return err
		}
		if m.waitForTasks && ref.TaskUID != nil {
			if err := m.waitTask(ctx, *ref.TaskUID); err != nil {
				return err
			}
		}
	}

	m.mu.Lock()
	if m.filterables[index] == nil {
		m.filterables[index] = map[string]bool{}
	}
	for k := range keys {
		m.filterables[index][k] = true
	}
	m.mu.Unlock()
	return nil
}

// knowsFilterable reports whether this instance has seen every key as
// filterable on index.
func (m *Meilisearch) knowsFilterable(index string, keys map[string]bool) bool {
	m.mu.Lock()
	defer m.mu.Unlock()
	known := m.filterables[index]
	for k := range keys {
		if !known[k] {
			return false
		}
	}
	return true
}

// forgetFilterables drops what this instance knows about index, so the next
// Index reads the setting again.
func (m *Meilisearch) forgetFilterables(index string) {
	m.mu.Lock()
	delete(m.filterables, index)
	m.mu.Unlock()
}

// filterablePatterns returns the attribute patterns of a filterable-attributes
// setting: a plain entry is one, and an object rule (Meilisearch v1.14) has
// its attributePatterns. An entry of another shape is kept by the caller and
// covers nothing.
func filterablePatterns(setting []json.RawMessage) []string {
	var patterns []string
	for _, entry := range setting {
		var plain string
		if json.Unmarshal(entry, &plain) == nil {
			patterns = append(patterns, plain)
			continue
		}
		var rule struct {
			AttributePatterns []string `json:"attributePatterns"`
		}
		if json.Unmarshal(entry, &rule) == nil {
			patterns = append(patterns, rule.AttributePatterns...)
		}
	}
	return patterns
}

// coveredBy reports whether one of patterns matches attr, with * standing
// for any run of characters, as in Meilisearch's attribute patterns.
func coveredBy(patterns []string, attr string) bool {
	for _, p := range patterns {
		if matchPattern(p, attr) {
			return true
		}
	}
	return false
}

func matchPattern(pattern, s string) bool {
	parts := strings.Split(pattern, "*")
	if len(parts) == 1 {
		return pattern == s
	}
	if !strings.HasPrefix(s, parts[0]) {
		return false
	}
	s = s[len(parts[0]):]
	last := parts[len(parts)-1]
	for _, part := range parts[1 : len(parts)-1] {
		i := strings.Index(s, part)
		if i < 0 {
			return false
		}
		s = s[i+len(part):]
	}
	return strings.HasSuffix(s, last)
}

// Delete removes documents by ID from the named Meilisearch index.
func (m *Meilisearch) Delete(ctx context.Context, index string, ids ...string) error {
	if err := validateIndexName(index); err != nil {
		return err
	}
	filtered := make([]string, 0, len(ids))
	for _, id := range ids {
		if id != "" {
			filtered = append(filtered, id)
		}
	}
	if len(filtered) == 0 {
		return nil
	}

	var ref meiliTaskRef
	err := m.doJSON(ctx, http.MethodPost,
		"/indexes/"+url.PathEscape(index)+"/documents/delete-batch",
		filtered, &ref)
	if isMeiliIndexNotFound(err) {
		return nil
	}
	if err != nil {
		return err
	}
	if m.waitForTasks && ref.TaskUID != nil {
		return m.waitTask(ctx, *ref.TaskUID)
	}
	return nil
}

// DeleteIndex deletes an entire Meilisearch index (useful in tests or reindexing).
func (m *Meilisearch) DeleteIndex(ctx context.Context, index string) error {
	if err := validateIndexName(index); err != nil {
		return err
	}
	var ref meiliTaskRef
	err := m.doJSON(ctx, http.MethodDelete, "/indexes/"+url.PathEscape(index), nil, &ref)
	if isMeiliIndexNotFound(err) {
		return nil
	}
	if err != nil {
		return err
	}
	m.mu.Lock()
	delete(m.filterables, index)
	m.mu.Unlock()
	if m.waitForTasks && ref.TaskUID != nil {
		return m.waitTask(ctx, *ref.TaskUID)
	}
	return nil
}

type meiliSearchRequest struct {
	Q              string     `json:"q"`
	Limit          int        `json:"limit"`
	Offset         int        `json:"offset"`
	Filter         [][]string `json:"filter,omitempty"`
	Facets         []string   `json:"facets,omitempty"`
	ShowRanking    bool       `json:"showRankingScore"`
	MatchingMethod string     `json:"matchingStrategy,omitempty"`
}

type meiliSearchHit struct {
	ID           string            `json:"id"`
	Title        string            `json:"title"`
	Body         string            `json:"body"`
	Attributes   map[string]string `json:"attributes"`
	RankingScore float64           `json:"_rankingScore"`
}

type meiliSearchResponse struct {
	Hits               []meiliSearchHit          `json:"hits"`
	EstimatedTotalHits int                       `json:"estimatedTotalHits"`
	TotalHits          *int                      `json:"totalHits"`
	FacetDistribution  map[string]map[string]int `json:"facetDistribution"`
}

// Search queries a Meilisearch index with optional filters, facets and pagination.
func (m *Meilisearch) Search(ctx context.Context, index string, q Query) (*Result, error) {
	if err := validateIndexName(index); err != nil {
		return nil, err
	}
	var err error
	q, err = validateQuery(q)
	if err != nil {
		return nil, err
	}

	trimmed := strings.TrimSpace(q.Text)
	tokens := tokenizeQuery(trimmed)
	if trimmed != "" && len(tokens) == 0 {
		return &Result{Hits: []Hit{}, Facets: emptyFacets(q.Facets)}, nil
	}

	reqBody := meiliSearchRequest{
		Q:              strings.Join(tokens, " "),
		Limit:          q.Limit,
		Offset:         q.Offset,
		ShowRanking:    true,
		MatchingMethod: "all",
	}

	if len(q.Filters) > 0 {
		keys := make([]string, 0, len(q.Filters))
		for k := range q.Filters {
			keys = append(keys, k)
		}
		sort.Strings(keys)
		for _, k := range keys {
			vals := q.Filters[k]
			if len(vals) == 0 {
				continue
			}
			orGroup := make([]string, len(vals))
			for i, v := range vals {
				orGroup[i] = fmt.Sprintf(`attributes.%s = "%s"`, k, escapeMeiliString(v))
			}
			reqBody.Filter = append(reqBody.Filter, orGroup)
		}
	}

	if len(q.Facets) > 0 {
		facets := make([]string, len(q.Facets))
		for i, f := range q.Facets {
			facets[i] = "attributes." + f
		}
		sort.Strings(facets)
		reqBody.Facets = facets
	}

	var raw meiliSearchResponse
	err = m.doJSON(ctx, http.MethodPost,
		"/indexes/"+url.PathEscape(index)+"/search",
		reqBody, &raw)
	if isMeiliUnindexedFilter(err) {
		// The setting lacks an attribute this instance took as filterable:
		// someone removed it. The next Index reads it again and puts it back.
		m.forgetFilterables(index)
		return &Result{Hits: []Hit{}, Facets: emptyFacets(q.Facets)}, nil
	}
	if isMeiliIndexNotFound(err) {
		return &Result{Hits: []Hit{}, Facets: emptyFacets(q.Facets)}, nil
	}
	if err != nil {
		return nil, err
	}

	total := raw.EstimatedTotalHits
	if raw.TotalHits != nil {
		total = *raw.TotalHits
	}

	hits := make([]Hit, len(raw.Hits))
	for i, h := range raw.Hits {
		hits[i] = Hit{
			ID:         h.ID,
			Title:      h.Title,
			Body:       h.Body,
			Attributes: h.Attributes,
			Score:      h.RankingScore,
		}
	}

	facets := emptyFacets(q.Facets)
	for rawKey, dist := range raw.FacetDistribution {
		key := strings.TrimPrefix(rawKey, "attributes.")
		if facets == nil {
			facets = map[string]map[string]int{}
		}
		if facets[key] == nil {
			facets[key] = map[string]int{}
		}
		for val, count := range dist {
			facets[key][val] = count
		}
	}

	return &Result{
		Hits:   hits,
		Total:  total,
		Facets: facets,
	}, nil
}

func (m *Meilisearch) waitTask(ctx context.Context, uid int64) error {
	waitCtx, cancel := context.WithTimeout(ctx, m.taskTimeout)
	defer cancel()

	for {
		var status meiliTaskStatus
		if err := m.doJSON(waitCtx, http.MethodGet, fmt.Sprintf("/tasks/%d", uid), nil, &status); err != nil {
			return err
		}
		switch status.Status {
		case "succeeded":
			return nil
		case "failed", "canceled":
			msg := status.Status
			if status.Error != nil && status.Error.Message != "" {
				msg = status.Error.Message
			}
			return fmt.Errorf("search: meilisearch task %d %s: %s", uid, status.Status, msg)
		}
		select {
		case <-waitCtx.Done():
			return fmt.Errorf("search: waiting for meilisearch task %d: %w", uid, waitCtx.Err())
		case <-time.After(m.pollDelay):
		}
	}
}

type meiliHTTPError struct {
	Status int
	Code   string
	Msg    string
}

func (e *meiliHTTPError) Error() string {
	if e.Code != "" {
		return fmt.Sprintf("search: meilisearch HTTP %d (%s): %s", e.Status, e.Code, e.Msg)
	}
	return fmt.Sprintf("search: meilisearch HTTP %d: %s", e.Status, e.Msg)
}

func isMeiliIndexNotFound(err error) bool {
	var he *meiliHTTPError
	// Meilisearch's own code, never the status alone: a 404 from a wrong base
	// path, a proxy or an ingress has no code, and read as a missing index it
	// made Delete succeed and Search find nothing (#379).
	return errors.As(err, &he) && he.Code == "index_not_found"
}

func isMeiliUnindexedFilter(err error) bool {
	var he *meiliHTTPError
	return errors.As(err, &he) && (he.Code == "invalid_search_filter" || he.Code == "invalid_search_facets")
}

func (m *Meilisearch) doJSON(ctx context.Context, method, path string, in, out any) error {
	var body io.Reader
	if in != nil {
		b, err := json.Marshal(in)
		if err != nil {
			return err
		}
		body = bytes.NewReader(b)
	}
	req, err := http.NewRequestWithContext(ctx, method, m.baseURL+path, body)
	if err != nil {
		return err
	}
	if in != nil {
		req.Header.Set("Content-Type", "application/json")
	}
	if m.apiKey != "" {
		req.Header.Set("Authorization", "Bearer "+m.apiKey)
	}

	res, err := m.client.Do(req)
	if err != nil {
		return err
	}
	defer res.Body.Close()

	respBytes, err := io.ReadAll(io.LimitReader(res.Body, 4<<20))
	if err != nil {
		return err
	}

	if res.StatusCode >= 400 {
		var eb meiliErrorBody
		_ = json.Unmarshal(respBytes, &eb)
		msg := eb.Message
		if msg == "" {
			// Not a Meilisearch error, so likely a proxy's or a web server's
			// page: enough of it to recognize, not all of it.
			msg = cutUTF8(strings.TrimSpace(string(respBytes)), maxForeignBody)
		}
		return &meiliHTTPError{Status: res.StatusCode, Code: eb.Code, Msg: msg}
	}

	if out != nil && len(respBytes) > 0 {
		if err := json.Unmarshal(respBytes, out); err != nil {
			return fmt.Errorf("search: decode meilisearch response: %w", err)
		}
	}
	return nil
}

func escapeMeiliString(s string) string {
	s = strings.ReplaceAll(s, `\`, `\\`)
	s = strings.ReplaceAll(s, `"`, `\"`)
	return s
}

// maxForeignBody is how much of a body that is not Meilisearch's goes into
// an error.
const maxForeignBody = 512

// cutUTF8 returns at most n bytes of s, ending on a whole character.
func cutUTF8(s string, n int) string {
	if len(s) <= n {
		return s
	}
	for n > 0 && !utf8.RuneStart(s[n]) {
		n--
	}
	return s[:n] + "…"
}
