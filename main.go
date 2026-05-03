package main

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log"
	"net"
	"net/http"
	"net/url"
	"os"
	"regexp"
	"sort"
	"strconv"
	"strings"
	"time"
)

const marker = "managed-by=netbird-technitium-sync"

type Config struct {
	NetBirdAPI                         string
	NetBirdToken                       string
	TechnitiumAPI                      string
	TechnitiumToken                    string
	Zone                               string
	TTL                                int
	Interval                           time.Duration
	RunOnce                            bool
	OnlyConnected                      bool
	CreateZone                         bool
	IncludeExtraDNS                    bool
	IncludePeerName                    bool
	IncludeHostname                    bool
	ClusterCatalogZone                 string
	AttachExistingZoneToClusterCatalog bool
}

type NetBirdPeer struct {
	ID             string   `json:"id"`
	Name           string   `json:"name"`
	Hostname       string   `json:"hostname"`
	IP             string   `json:"ip"`
	Connected      bool     `json:"connected"`
	DNSLabel       string   `json:"dns_label"`
	ExtraDNSLabels []string `json:"extra_dns_labels"`
}

type apiStatus struct {
	Status            string          `json:"status"`
	ErrorMessage      string          `json:"errorMessage"`
	InnerErrorMessage string          `json:"innerErrorMessage"`
	Response          json.RawMessage `json:"response"`
}

type zoneListResponse struct {
	Zones []struct {
		Name string `json:"name"`
		Type string `json:"type"`
	} `json:"zones"`
}

type sessionInfoResponse struct {
	ClusterInitialized bool   `json:"clusterInitialized"`
	ClusterDomain      string `json:"clusterDomain"`
	Info               struct {
		ClusterInitialized bool   `json:"clusterInitialized"`
		ClusterDomain      string `json:"clusterDomain"`
	} `json:"info"`
}

func (s sessionInfoResponse) clusterEnabled() bool {
	return s.ClusterInitialized || s.Info.ClusterInitialized
}

func (s sessionInfoResponse) clusterDomain() string {
	if s.Info.ClusterDomain != "" {
		return s.Info.ClusterDomain
	}
	return s.ClusterDomain
}

type zoneOptionsResponse struct {
	Name                      string   `json:"name"`
	Type                      string   `json:"type"`
	Catalog                   string   `json:"catalog"`
	AvailableCatalogZoneNames []string `json:"availableCatalogZoneNames"`
}

type recordsResponse struct {
	Records []technitiumRecord `json:"records"`
}

type technitiumRecord struct {
	Name     string          `json:"name"`
	Type     string          `json:"type"`
	Comments json.RawMessage `json:"comments"`
	RData    struct {
		IPAddress string `json:"ipAddress"`
	} `json:"rData"`
}

type desiredRecord struct {
	Name    string
	Type    string
	IP      string
	TTL     int
	Comment string
}

type apiClient struct {
	baseURL string
	token   string
	mode    string // netbird or technitium
	client  *http.Client
}

func main() {
	log.SetFlags(log.LstdFlags | log.Lmicroseconds)

	cfg, err := loadConfig()
	if err != nil {
		log.Fatalf("config error: %v", err)
	}

	if cfg.RunOnce {
		if err := syncOnce(context.Background(), cfg); err != nil {
			log.Fatalf("sync failed: %v", err)
		}
		return
	}

	for {
		if err := syncOnce(context.Background(), cfg); err != nil {
			log.Printf("sync failed: %v", err)
		}
		time.Sleep(cfg.Interval)
	}
}

func loadConfig() (Config, error) {
	ttl, err := getenvInt("TTL", 300)
	if err != nil {
		return Config{}, err
	}

	interval, err := time.ParseDuration(getenv("INTERVAL", "5m"))
	if err != nil {
		return Config{}, fmt.Errorf("INTERVAL: %w", err)
	}

	cfg := Config{
		NetBirdAPI:                         strings.TrimRight(getenv("NETBIRD_API", "https://api.netbird.io"), "/"),
		NetBirdToken:                       os.Getenv("NETBIRD_TOKEN"),
		TechnitiumAPI:                      strings.TrimRight(getenv("TECHNITIUM_API", "http://technitium:5380"), "/"),
		TechnitiumToken:                    os.Getenv("TECHNITIUM_TOKEN"),
		Zone:                               normalizeZone(getenv("ZONE", "nb.lan")),
		TTL:                                ttl,
		Interval:                           interval,
		RunOnce:                            getenvBool("RUN_ONCE", false),
		OnlyConnected:                      getenvBool("ONLY_CONNECTED", false),
		CreateZone:                         getenvBool("CREATE_ZONE", true),
		IncludeExtraDNS:                    getenvBool("INCLUDE_EXTRA_DNS_LABELS", true),
		IncludePeerName:                    getenvBool("INCLUDE_PEER_NAME", true),
		IncludeHostname:                    getenvBool("INCLUDE_HOSTNAME", false),
		ClusterCatalogZone:                 getenv("CLUSTER_CATALOG_ZONE", "auto"),
		AttachExistingZoneToClusterCatalog: getenvBool("ATTACH_EXISTING_ZONE_TO_CLUSTER_CATALOG", true),
	}

	if cfg.NetBirdToken == "" {
		return Config{}, errors.New("NETBIRD_TOKEN is required")
	}
	if cfg.TechnitiumToken == "" {
		return Config{}, errors.New("TECHNITIUM_TOKEN is required")
	}
	if cfg.Zone == "" {
		return Config{}, errors.New("ZONE is required")
	}
	if cfg.TTL <= 0 {
		return Config{}, errors.New("TTL must be greater than 0")
	}
	if cfg.Interval <= 0 {
		return Config{}, errors.New("INTERVAL must be greater than 0")
	}

	return cfg, nil
}

func syncOnce(ctx context.Context, cfg Config) error {
	nb := &apiClient{
		baseURL: cfg.NetBirdAPI,
		token:   cfg.NetBirdToken,
		mode:    "netbird",
		client:  &http.Client{Timeout: 30 * time.Second},
	}
	tdns := &apiClient{
		baseURL: cfg.TechnitiumAPI,
		token:   cfg.TechnitiumToken,
		mode:    "technitium",
		client:  &http.Client{Timeout: 30 * time.Second},
	}

	peers, err := listNetBirdPeers(ctx, nb)
	if err != nil {
		return err
	}

	if cfg.CreateZone {
		catalogZone, err := resolveClusterCatalogZone(ctx, tdns, cfg)
		if err != nil {
			return err
		}
		if err := ensureZone(ctx, tdns, cfg.Zone, catalogZone, cfg.AttachExistingZoneToClusterCatalog); err != nil {
			return err
		}
	}

	desired := buildDesiredRecords(peers, cfg)
	log.Printf("found %d peers, built %d desired records", len(peers), len(desired))

	managed, err := listManagedRecords(ctx, tdns, cfg.Zone)
	if err != nil {
		return err
	}

	existing := make(map[string]struct{}, len(managed))
	for _, rec := range managed {
		key := recordKey(rec.Name, rec.Type, rec.RData.IPAddress)
		if _, keep := desired[key]; keep {
			existing[key] = struct{}{}
			continue
		}

		if err := deleteRecord(ctx, tdns, cfg.Zone, rec.Name, rec.Type, rec.RData.IPAddress); err != nil {
			return err
		}
		log.Printf("deleted stale %s %s %s", rec.Name, rec.Type, rec.RData.IPAddress)
	}

	keys := make([]string, 0, len(desired))
	for key := range desired {
		keys = append(keys, key)
	}
	sort.Strings(keys)

	added := 0
	for _, key := range keys {
		if _, ok := existing[key]; ok {
			continue
		}
		rec := desired[key]
		if err := addRecord(ctx, tdns, cfg.Zone, rec); err != nil {
			return err
		}
		log.Printf("added %s %s %s", rec.Name, rec.Type, rec.IP)
		added++
	}

	log.Printf("sync complete: managed=%d added=%d desired=%d", len(managed), added, len(desired))
	return nil
}

func listNetBirdPeers(ctx context.Context, c *apiClient) ([]NetBirdPeer, error) {
	var peers []NetBirdPeer
	if err := c.doJSON(ctx, http.MethodGet, "/api/peers", nil, &peers); err != nil {
		return nil, fmt.Errorf("list netbird peers: %w", err)
	}
	return peers, nil
}

func resolveClusterCatalogZone(ctx context.Context, c *apiClient, cfg Config) (string, error) {
	configured := strings.TrimSpace(cfg.ClusterCatalogZone)
	if isDisabledValue(configured) {
		return "", nil
	}

	if configured != "" && !strings.EqualFold(configured, "auto") {
		return normalizeZone(configured), nil
	}

	session, err := getSessionInfo(ctx, c)
	if err != nil {
		return "", fmt.Errorf("detect Technitium cluster state: %w", err)
	}

	if !session.clusterEnabled() {
		log.Printf("Technitium cluster not initialized; zone %s will be created without catalog", cfg.Zone)
		return "", nil
	}

	clusterDomain := normalizeZone(session.clusterDomain())
	if clusterDomain == "" {
		return "", errors.New("Technitium cluster is initialized, but clusterDomain is empty; set CLUSTER_CATALOG_ZONE explicitly")
	}

	catalogZone := normalizeZone("cluster-catalog." + clusterDomain)
	log.Printf("Technitium cluster detected; using catalog zone %s", catalogZone)
	return catalogZone, nil
}

func getSessionInfo(ctx context.Context, c *apiClient) (sessionInfoResponse, error) {
	var status apiStatus
	if err := c.doJSON(ctx, http.MethodGet, "/api/user/session/get", nil, &status); err != nil {
		return sessionInfoResponse{}, err
	}
	if err := checkStatus(status); err != nil {
		return sessionInfoResponse{}, err
	}

	var si sessionInfoResponse
	if err := json.Unmarshal(status.Response, &si); err != nil {
		return sessionInfoResponse{}, fmt.Errorf("decode session info: %w", err)
	}
	return si, nil
}

func ensureZone(ctx context.Context, c *apiClient, zone, catalogZone string, attachExisting bool) error {
	params := url.Values{}
	params.Set("pageNumber", "1")
	params.Set("zonesPerPage", "1000")

	var status apiStatus
	if err := c.doJSON(ctx, http.MethodGet, "/api/zones/list", params, &status); err != nil {
		return fmt.Errorf("list technitium zones: %w", err)
	}
	if err := checkStatus(status); err != nil {
		return fmt.Errorf("list technitium zones: %w", err)
	}

	var zr zoneListResponse
	if err := json.Unmarshal(status.Response, &zr); err != nil {
		return fmt.Errorf("decode technitium zones: %w", err)
	}

	for _, z := range zr.Zones {
		if normalizeZone(z.Name) != zone {
			continue
		}

		if z.Type != "" && z.Type != "Primary" {
			log.Printf("warning: zone %s exists as type %s; record updates may fail if it is not writable on this node", zone, z.Type)
		}

		if catalogZone != "" && attachExisting {
			return ensureZoneCatalog(ctx, c, zone, catalogZone)
		}

		if catalogZone != "" && !attachExisting {
			log.Printf("zone %s already exists; not attaching to catalog because ATTACH_EXISTING_ZONE_TO_CLUSTER_CATALOG=false", zone)
		}
		return nil
	}

	createParams := url.Values{}
	createParams.Set("zone", zone)
	createParams.Set("type", "Primary")
	if catalogZone != "" {
		createParams.Set("catalog", catalogZone)
	}

	var createStatus apiStatus
	if err := c.doJSON(ctx, http.MethodPost, "/api/zones/create", createParams, &createStatus); err != nil {
		return fmt.Errorf("create technitium zone %q: %w", zone, err)
	}
	if err := checkStatus(createStatus); err != nil {
		return fmt.Errorf("create technitium zone %q: %w", zone, err)
	}

	if catalogZone != "" {
		if err := ensureZoneCatalog(ctx, c, zone, catalogZone); err != nil {
			return err
		}
		log.Printf("created Technitium zone %s and attached it to catalog %s", zone, catalogZone)
		return nil
	}

	log.Printf("created Technitium zone %s", zone)
	return nil
}

func ensureZoneCatalog(ctx context.Context, c *apiClient, zone, catalogZone string) error {
	catalogZone = normalizeZone(catalogZone)
	if catalogZone == "" {
		return nil
	}

	opts, err := getZoneOptions(ctx, c, zone)
	if err != nil {
		return err
	}

	if normalizeZone(opts.Catalog) == catalogZone {
		log.Printf("zone %s is already attached to catalog %s", zone, catalogZone)
		return nil
	}

	if len(opts.AvailableCatalogZoneNames) > 0 && !catalogNameAvailable(opts.AvailableCatalogZoneNames, catalogZone) {
		return fmt.Errorf("catalog zone %s is not available on Technitium node; available catalogs: %s", catalogZone, strings.Join(opts.AvailableCatalogZoneNames, ", "))
	}

	params := url.Values{}
	params.Set("zone", zone)
	params.Set("catalog", catalogZone)

	var status apiStatus
	if err := c.doJSON(ctx, http.MethodPost, "/api/zones/options/set", params, &status); err != nil {
		return fmt.Errorf("attach zone %s to catalog %s: %w", zone, catalogZone, err)
	}
	if err := checkStatus(status); err != nil {
		return fmt.Errorf("attach zone %s to catalog %s: %w", zone, catalogZone, err)
	}

	opts, err = getZoneOptions(ctx, c, zone)
	if err != nil {
		return err
	}
	if normalizeZone(opts.Catalog) != catalogZone {
		return fmt.Errorf("zone %s was not attached to catalog %s; current catalog is %q", zone, catalogZone, opts.Catalog)
	}

	log.Printf("attached zone %s to catalog %s", zone, catalogZone)
	return nil
}

func getZoneOptions(ctx context.Context, c *apiClient, zone string) (zoneOptionsResponse, error) {
	params := url.Values{}
	params.Set("zone", zone)
	params.Set("includeAvailableCatalogZoneNames", "true")

	var status apiStatus
	if err := c.doJSON(ctx, http.MethodGet, "/api/zones/options/get", params, &status); err != nil {
		return zoneOptionsResponse{}, fmt.Errorf("get zone options for %s: %w", zone, err)
	}
	if err := checkStatus(status); err != nil {
		return zoneOptionsResponse{}, fmt.Errorf("get zone options for %s: %w", zone, err)
	}

	var opts zoneOptionsResponse
	if err := json.Unmarshal(status.Response, &opts); err != nil {
		return zoneOptionsResponse{}, fmt.Errorf("decode zone options for %s: %w", zone, err)
	}
	return opts, nil
}

func catalogNameAvailable(names []string, catalogZone string) bool {
	want := normalizeZone(catalogZone)
	for _, name := range names {
		if normalizeZone(name) == want {
			return true
		}
	}
	return false
}

func isDisabledValue(v string) bool {
	v = strings.ToLower(strings.TrimSpace(v))
	switch v {
	case "", "0", "false", "no", "n", "off", "none", "disabled", "disable", "-":
		return true
	default:
		return false
	}
}

func listManagedRecords(ctx context.Context, c *apiClient, zone string) ([]technitiumRecord, error) {
	params := url.Values{}
	params.Set("domain", zone)
	params.Set("zone", zone)
	params.Set("listZone", "true")

	var status apiStatus
	if err := c.doJSON(ctx, http.MethodGet, "/api/zones/records/get", params, &status); err != nil {
		return nil, fmt.Errorf("get records: %w", err)
	}
	if err := checkStatus(status); err != nil {
		return nil, fmt.Errorf("get records: %w", err)
	}

	var rr recordsResponse
	if err := json.Unmarshal(status.Response, &rr); err != nil {
		return nil, fmt.Errorf("decode records: %w", err)
	}

	out := make([]technitiumRecord, 0)
	for _, rec := range rr.Records {
		if rec.RData.IPAddress == "" {
			continue
		}
		if rec.Type != "A" && rec.Type != "AAAA" {
			continue
		}
		if commentsContain(rec.Comments, marker) {
			out = append(out, rec)
		}
	}
	return out, nil
}

func addRecord(ctx context.Context, c *apiClient, zone string, rec desiredRecord) error {
	params := url.Values{}
	params.Set("zone", zone)
	params.Set("domain", rec.Name)
	params.Set("type", rec.Type)
	params.Set("ipAddress", rec.IP)
	params.Set("ttl", strconv.Itoa(rec.TTL))
	params.Set("overwrite", "false")
	params.Set("comments", rec.Comment)

	var status apiStatus
	if err := c.doJSON(ctx, http.MethodPost, "/api/zones/records/add", params, &status); err != nil {
		return fmt.Errorf("add record %s %s %s: %w", rec.Name, rec.Type, rec.IP, err)
	}
	if err := checkStatus(status); err != nil {
		return fmt.Errorf("add record %s %s %s: %w", rec.Name, rec.Type, rec.IP, err)
	}
	return nil
}

func deleteRecord(ctx context.Context, c *apiClient, zone, name, typ, ip string) error {
	params := url.Values{}
	params.Set("zone", zone)
	params.Set("domain", name)
	params.Set("type", typ)
	params.Set("ipAddress", ip)

	var status apiStatus
	if err := c.doJSON(ctx, http.MethodPost, "/api/zones/records/delete", params, &status); err != nil {
		return fmt.Errorf("delete record %s %s %s: %w", name, typ, ip, err)
	}
	if err := checkStatus(status); err != nil {
		return fmt.Errorf("delete record %s %s %s: %w", name, typ, ip, err)
	}
	return nil
}

func buildDesiredRecords(peers []NetBirdPeer, cfg Config) map[string]desiredRecord {
	desired := make(map[string]desiredRecord)

	for _, p := range peers {
		if cfg.OnlyConnected && !p.Connected {
			continue
		}

		ip := net.ParseIP(strings.TrimSpace(p.IP))
		if ip == nil {
			log.Printf("skip peer %q: invalid IP %q", p.Name, p.IP)
			continue
		}

		typ := "AAAA"
		ipStr := ip.String()
		if ip.To4() != nil {
			typ = "A"
			ipStr = ip.To4().String()
		}

		labels := make(map[string]struct{})
		if cfg.IncludePeerName {
			addLabel(labels, p.Name)
			addLabel(labels, leftMostLabel(p.DNSLabel))
		}
		if cfg.IncludeHostname {
			addLabel(labels, p.Hostname)
		}
		if cfg.IncludeExtraDNS {
			for _, label := range p.ExtraDNSLabels {
				addLabel(labels, label)
			}
		}

		for label := range labels {
			name := labelToFQDN(label, cfg.Zone)
			if name == "" {
				continue
			}
			rec := desiredRecord{
				Name:    name,
				Type:    typ,
				IP:      ipStr,
				TTL:     cfg.TTL,
				Comment: fmt.Sprintf("%s; peer-id=%s; peer-name=%s", marker, p.ID, p.Name),
			}
			desired[recordKey(rec.Name, rec.Type, rec.IP)] = rec
		}
	}

	return desired
}

func (c *apiClient) doJSON(ctx context.Context, method, path string, params url.Values, out any) error {
	u, err := url.Parse(c.baseURL + path)
	if err != nil {
		return err
	}

	var body io.Reader
	if method == http.MethodGet {
		u.RawQuery = params.Encode()
	} else if params != nil {
		body = strings.NewReader(params.Encode())
	}

	req, err := http.NewRequestWithContext(ctx, method, u.String(), body)
	if err != nil {
		return err
	}

	req.Header.Set("Accept", "application/json")
	switch c.mode {
	case "netbird":
		req.Header.Set("Authorization", "Token "+c.token)
	case "technitium":
		req.Header.Set("Authorization", "Bearer "+c.token)
		if method != http.MethodGet {
			req.Header.Set("Content-Type", "application/x-www-form-urlencoded")
		}
	default:
		return fmt.Errorf("unknown client mode %q", c.mode)
	}

	resp, err := c.client.Do(req)
	if err != nil {
		return err
	}
	defer resp.Body.Close()

	data, err := io.ReadAll(resp.Body)
	if err != nil {
		return err
	}
	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		return fmt.Errorf("http %d: %s", resp.StatusCode, strings.TrimSpace(string(data)))
	}
	if err := json.Unmarshal(data, out); err != nil {
		return fmt.Errorf("decode json: %w; body=%s", err, strings.TrimSpace(string(data)))
	}
	return nil
}

func checkStatus(s apiStatus) error {
	if s.Status == "" || s.Status == "ok" {
		return nil
	}
	if s.ErrorMessage != "" {
		return errors.New(s.ErrorMessage)
	}
	if s.InnerErrorMessage != "" {
		return errors.New(s.InnerErrorMessage)
	}
	return fmt.Errorf("api status %q", s.Status)
}

func addLabel(dst map[string]struct{}, raw string) {
	label := normalizeLabel(raw)
	if label == "" {
		return
	}
	dst[label] = struct{}{}
}

func normalizeLabel(s string) string {
	s = strings.TrimSpace(strings.ToLower(s))
	s = strings.TrimSuffix(s, ".")
	if s == "" {
		return ""
	}

	wildcard := false
	if strings.HasPrefix(s, "*.") || s == "*" {
		wildcard = true
		s = strings.TrimPrefix(s, "*.")
		s = strings.TrimPrefix(s, "*")
	}

	// If somebody passes a FQDN, use only the left-most host label.
	if strings.Contains(s, ".") {
		s = strings.Split(s, ".")[0]
	}

	reInvalid := regexp.MustCompile(`[^a-z0-9-]+`)
	reDash := regexp.MustCompile(`-+`)
	s = reInvalid.ReplaceAllString(s, "-")
	s = reDash.ReplaceAllString(s, "-")
	s = strings.Trim(s, "-")

	if s == "" && !wildcard {
		return ""
	}
	if wildcard {
		if s == "" {
			return "*"
		}
		return "*." + s
	}
	return s
}

func leftMostLabel(s string) string {
	s = strings.TrimSpace(strings.ToLower(strings.TrimSuffix(s, ".")))
	if s == "" {
		return ""
	}
	return strings.Split(s, ".")[0]
}

func labelToFQDN(label, zone string) string {
	label = strings.TrimSuffix(label, ".")
	zone = normalizeZone(zone)
	if label == "" || zone == "" {
		return ""
	}
	if strings.HasSuffix(label, "."+zone) || label == zone {
		return label
	}
	return label + "." + zone
}

func normalizeZone(zone string) string {
	zone = strings.TrimSpace(strings.ToLower(zone))
	zone = strings.Trim(zone, ".")
	return zone
}

func recordKey(name, typ, ip string) string {
	return strings.ToLower(name) + "|" + strings.ToUpper(typ) + "|" + ip
}

func commentsContain(raw json.RawMessage, needle string) bool {
	if len(raw) == 0 || string(raw) == "null" {
		return false
	}
	var s string
	if err := json.Unmarshal(raw, &s); err == nil {
		return strings.Contains(s, needle)
	}
	var arr []string
	if err := json.Unmarshal(raw, &arr); err == nil {
		for _, item := range arr {
			if strings.Contains(item, needle) {
				return true
			}
		}
	}
	return strings.Contains(string(raw), needle)
}

func getenv(key, fallback string) string {
	if v := os.Getenv(key); v != "" {
		return v
	}
	return fallback
}

func getenvBool(key string, fallback bool) bool {
	v := strings.ToLower(strings.TrimSpace(os.Getenv(key)))
	switch v {
	case "1", "true", "yes", "y", "on":
		return true
	case "0", "false", "no", "n", "off":
		return false
	default:
		return fallback
	}
}

func getenvInt(key string, fallback int) (int, error) {
	v := strings.TrimSpace(os.Getenv(key))
	if v == "" {
		return fallback, nil
	}
	n, err := strconv.Atoi(v)
	if err != nil {
		return 0, fmt.Errorf("%s: %w", key, err)
	}
	return n, nil
}
