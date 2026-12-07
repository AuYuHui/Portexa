package discovery

import (
	"bytes"
	"context"
	"crypto/rand"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"net"
	"net/netip"
	"sort"
	"strconv"
	"strings"
	"sync"
	"time"
	"unicode"
	"unicode/utf8"
)

type Access struct {
	IPAddress string `json:"ip_address"`
	Port      int    `json:"port"`
}

type Candidate struct {
	ID             string   `json:"id"`
	Protocol       string   `json:"protocol,omitempty"`
	BrokerName     string   `json:"broker_name"`
	ServerName     string   `json:"server_name"`
	Demo           bool     `json:"demo"`
	Endpoints      []Access `json:"endpoints"`
	SourceName     string   `json:"source_name"`
	SourceURL      string   `json:"source_url"`
	FetchedAtMS    int64    `json:"fetched_at_ms"`
	ExpiresAtMS    int64    `json:"expires_at_ms"`
	EvidenceSHA256 []byte   `json:"-"`
	EvidenceBody   []byte   `json:"-"`
}

type Options struct {
	Fetch       Fetcher
	FetchMT5    Fetcher
	AllowTarget func(string) bool
	Resolve     func(context.Context, string) ([]netip.Addr, error)
	Now         func() time.Time
}

type entry struct {
	candidates  []Candidate
	serverNames []ServerName
	expires     int64
	bytes       int
	created     int64
}
type cacheKey struct {
	query string
	mt5   bool
}

type Catalog struct {
	fetch    Fetcher
	fetchMT5 Fetcher
	allow    func(string) bool
	resolve  func(context.Context, string) ([]netip.Addr, error)
	now      func() time.Time
	mu       sync.Mutex
	cache    map[cacheKey]entry
	slots    chan struct{}
}

func New(options Options) *Catalog {
	if options.Fetch == nil {
		options.Fetch = HTTPFetcher(nil)
	}
	if options.FetchMT5 == nil {
		options.FetchMT5 = MT5HTTPFetcher(nil)
	}
	if options.Now == nil {
		options.Now = time.Now
	}
	if options.Resolve == nil {
		options.Resolve = func(ctx context.Context, host string) ([]netip.Addr, error) {
			return net.DefaultResolver.LookupNetIP(ctx, "ip", host)
		}
	}
	return &Catalog{fetch: options.Fetch, fetchMT5: options.FetchMT5, allow: options.AllowTarget, resolve: options.Resolve, now: options.Now, cache: map[cacheKey]entry{}, slots: make(chan struct{}, 2)}
}

func validText(text string, max int) bool {
	if !utf8.ValidString(text) || len(text) == 0 || len(text) > max {
		return false
	}
	for _, r := range text {
		if unicode.IsControl(r) {
			return false
		}
	}
	return true
}

func (c *Catalog) Search(ctx context.Context, query string) ([]Candidate, error) {
	result, err := c.search(ctx, query, false)
	if err != nil {
		return nil, err
	}
	return copyList(result.candidates), nil
}

func (c *Catalog) SearchMT5(ctx context.Context, query string) ([]Candidate, error) {
	result, err := c.search(ctx, query, true)
	if err != nil {
		return nil, err
	}
	return copyList(result.candidates), nil
}

func (c *Catalog) search(ctx context.Context, query string, mt5 bool) (entry, error) {
	query = strings.TrimSpace(query)
	if utf8.RuneCountInString(query) < 2 || utf8.RuneCountInString(query) > 80 || !validText(query, 320) {
		return entry{}, ErrQuery
	}
	key := cacheKey{query: strings.ToLower(query), mt5: mt5}
	c.mu.Lock()
	c.expireLocked()
	if cached, ok := c.cache[key]; ok {
		c.mu.Unlock()
		return cached, nil
	}
	c.mu.Unlock()
	select {
	case c.slots <- struct{}{}:
		defer func() { <-c.slots }()
	case <-ctx.Done():
		return entry{}, ctx.Err()
	default:
		return entry{}, ErrBusy
	}
	ctx, cancel := context.WithTimeout(ctx, 12*time.Second)
	defer cancel()
	fetch := c.fetch
	if mt5 {
		fetch = c.fetchMT5
	}
	body, err := fetch(ctx, query)
	if err != nil {
		return entry{}, err
	}
	if len(body) > MaxBody {
		return entry{}, ErrUnavailable
	}
	now := c.now()
	result := entry{expires: now.Add(15 * time.Minute).UnixMilli(), bytes: len(body), created: now.UnixNano()}
	if mt5 {
		result.candidates, result.serverNames, err = c.parseMT5(ctx, body, now)
	} else {
		result.candidates, err = c.parse(ctx, body, now)
	}
	if err != nil {
		return entry{}, err
	}
	if err := ctx.Err(); err != nil {
		return entry{}, err
	}
	list := result.candidates
	sort.SliceStable(list, func(i, j int) bool {
		iExact, jExact := strings.EqualFold(list[i].ServerName, query), strings.EqualFold(list[j].ServerName, query)
		if iExact != jExact {
			return iExact
		}
		if list[i].BrokerName != list[j].BrokerName {
			return list[i].BrokerName < list[j].BrokerName
		}
		return list[i].ServerName < list[j].ServerName
	})
	c.mu.Lock()
	defer c.mu.Unlock()
	c.expireLocked()
	c.cache[key] = result
	for len(c.cache) > 32 || c.cacheBytes() > 8<<20 {
		var oldest cacheKey
		at := int64(1<<63 - 1)
		for name, value := range c.cache {
			if value.created < at {
				oldest, at = name, value.created
			}
		}
		delete(c.cache, oldest)
	}
	return result, nil
}

func (c *Catalog) Candidate(id string) (Candidate, error) {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.expireLocked()
	for _, cached := range c.cache {
		for _, candidate := range cached.candidates {
			if candidate.ID == id {
				return copyList([]Candidate{candidate})[0], nil
			}
		}
	}
	return Candidate{}, ErrExpired
}

func (c *Catalog) expireLocked() {
	for key, value := range c.cache {
		if value.expires <= c.now().UnixMilli() {
			delete(c.cache, key)
		}
	}
}
func (c *Catalog) cacheBytes() int {
	n := 0
	for _, value := range c.cache {
		n += value.bytes
	}
	return n
}
func copyList(list []Candidate) []Candidate {
	out := make([]Candidate, len(list))
	copy(out, list)
	for i := range out {
		out[i].Endpoints = append([]Access{}, out[i].Endpoints...)
		out[i].EvidenceSHA256 = append([]byte{}, out[i].EvidenceSHA256...)
	}
	return out
}

const (
	maxDNSLookups    = 16
	maxDNSWorkers    = 16
	dnsLookupTimeout = 1500 * time.Millisecond
)

func (c *Catalog) parse(ctx context.Context, body []byte, now time.Time) ([]Candidate, error) {
	start := bytes.IndexByte(body, '{')
	// The native directory returns a prelude before JSON (44 bytes observed).
	// Keep it bounded without rejecting legitimate framed directory responses.
	if start < 0 || start > 1024 {
		return nil, ErrUnavailable
	}
	var document struct {
		Result *[]struct {
			Company string `json:"company"`
			Results []struct {
				Name   string          `json:"name"`
				Access []string        `json:"access"`
				Demo   json.RawMessage `json:"is_demo"`
			} `json:"results"`
		} `json:"result"`
	}
	if json.Unmarshal(body[start:], &document) != nil || document.Result == nil {
		return nil, ErrUnavailable
	}
	digest := sha256.Sum256(body)
	result := make([]Candidate, 0)
	rawAccess := make([][]string, 0)
	seen := map[string]bool{}
	for _, company := range *document.Result {
		if !validText(company.Company, 128) {
			continue
		}
		for _, server := range company.Results {
			if !validText(server.Name, 128) || seen[company.Company+"\x00"+server.Name] {
				continue
			}
			seen[company.Company+"\x00"+server.Name] = true
			var id [16]byte
			if _, err := rand.Read(id[:]); err != nil {
				return nil, ErrUnavailable
			}
			candidate := Candidate{ID: hex.EncodeToString(id[:]), BrokerName: company.Company, ServerName: server.Name, Demo: string(server.Demo) == "1" || string(server.Demo) == "true", Endpoints: make([]Access, 0), SourceName: SourceName, SourceURL: SourceURL, FetchedAtMS: now.UnixMilli(), ExpiresAtMS: now.Add(15 * time.Minute).UnixMilli(), EvidenceSHA256: digest[:], EvidenceBody: body}
			result = append(result, candidate)
			rawAccess = append(rawAccess, server.Access)
			if len(result) >= 200 {
				break
			}
		}
		if len(result) >= 200 {
			break
		}
	}
	if err := c.populateEndpoints(ctx, result, rawAccess); err != nil {
		return nil, err
	}
	return result, nil
}

type parsedAddress struct {
	host    string
	port    int
	isIP    bool
	literal Access
	valid   bool
}

func (c *Catalog) populateEndpoints(ctx context.Context, candidates []Candidate, rawAccess [][]string) error {
	if c.allow == nil {
		return ctx.Err()
	}

	parsed := make(map[string]parsedAddress)
	hostIndex := make(map[string]int)
	dnsHosts := make([]string, 0, maxDNSLookups)

	for _, list := range rawAccess {
		for _, address := range list {
			if _, ok := parsed[address]; ok {
				continue
			}
			entry := c.classifyAddress(address)
			parsed[address] = entry
			if entry.valid && !entry.isIP {
				if _, exists := hostIndex[entry.host]; !exists && len(dnsHosts) < maxDNSLookups {
					hostIndex[entry.host] = len(dnsHosts)
					dnsHosts = append(dnsHosts, entry.host)
				}
			}
		}
	}

	hostIPs := c.resolveHostsConcurrent(ctx, dnsHosts)
	if err := ctx.Err(); err != nil {
		return err
	}

	allowedByHost := make(map[string][]string, len(dnsHosts))
	for idx, host := range dnsHosts {
		ips := hostIPs[idx]
		if len(ips) == 0 {
			continue
		}
		allowed := make([]string, 0, min(len(ips), 8))
		for _, ip := range ips {
			addr := ip.Unmap().String()
			if c.allow(addr) && len(allowed) < 8 {
				allowed = append(allowed, addr)
			}
		}
		if len(allowed) > 0 {
			allowedByHost[host] = allowed
		}
	}

	for i, list := range rawAccess {
		endpoints := candidates[i].Endpoints
		for _, address := range list {
			entry := parsed[address]
			if !entry.valid {
				continue
			}
			if entry.isIP {
				endpoints = appendUniqueEndpoint(endpoints, entry.literal)
				continue
			}
			for _, ip := range allowedByHost[entry.host] {
				endpoints = appendUniqueEndpoint(endpoints, Access{IPAddress: ip, Port: entry.port})
			}
		}
		candidates[i].Endpoints = endpoints
	}
	return nil
}

func (c *Catalog) classifyAddress(address string) parsedAddress {
	host, portText, err := net.SplitHostPort(address)
	if err != nil {
		return parsedAddress{} // Never guess a missing port.
	}
	port, err := strconv.Atoi(portText)
	if err != nil || port < 1 || port > 65535 {
		return parsedAddress{}
	}
	if ip, err := netip.ParseAddr(host); err == nil {
		ipStr := ip.String()
		if c.allow(ipStr) {
			return parsedAddress{isIP: true, literal: Access{IPAddress: ipStr, Port: port}, valid: true}
		}
		return parsedAddress{}
	}
	if !validText(host, 253) || strings.ContainsAny(host, "/@:% ") || !strings.Contains(host, ".") {
		return parsedAddress{}
	}
	return parsedAddress{host: host, port: port, valid: true}
}

func (c *Catalog) resolveHostsConcurrent(ctx context.Context, hosts []string) [][]netip.Addr {
	if len(hosts) == 0 {
		return nil
	}
	results := make([][]netip.Addr, len(hosts))
	if len(hosts) == 1 {
		if ctx.Err() == nil {
			dnsCtx, cancel := context.WithTimeout(ctx, dnsLookupTimeout)
			ips, err := c.resolve(dnsCtx, hosts[0])
			cancel()
			if err == nil {
				results[0] = ips
			}
		}
		return results
	}

	sem := make(chan struct{}, min(len(hosts), maxDNSWorkers))
	var wg sync.WaitGroup
loop:
	for idx, host := range hosts {
		select {
		case <-ctx.Done():
			break loop
		case sem <- struct{}{}:
		}
		if ctx.Err() != nil {
			<-sem
			break
		}
		wg.Add(1)
		go func(i int, h string) {
			defer wg.Done()
			defer func() { <-sem }()
			if ctx.Err() != nil {
				return
			}
			dnsCtx, cancel := context.WithTimeout(ctx, dnsLookupTimeout)
			defer cancel()
			if ips, err := c.resolve(dnsCtx, h); err == nil {
				results[i] = ips
			}
		}(idx, host)
	}
	wg.Wait()
	return results
}

func appendUniqueEndpoint(endpoints []Access, endpoint Access) []Access {
	if len(endpoints) >= 24 {
		return endpoints
	}
	for _, known := range endpoints {
		if known == endpoint {
			return endpoints
		}
	}
	return append(endpoints, endpoint)
}
