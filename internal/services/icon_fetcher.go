package services

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"strings"
	"sync"
	"time"

	"github.com/ethereum/go-ethereum/common"
	"golang.org/x/time/rate"

	"neuroarb/internal/storage/postgres"
	"neuroarb/pkg/logger"
)

// chainNameMapping maps internal chain names to TrustWallet asset directory names
var chainNameMapping = map[string]string{
	"bsc":       "smartchain",
	"arbitrum":  "arbitrum",
	"polygon":   "polygon",
	"optimism":  "optimism",
	"base":      "base",
	"avalanche": "avalanchec",
	"fantom":    "fantom",
	"linea":     "linea",
	"scroll":    "scroll",
	"zksync":    "zksync",
	"blast":     "blast",
	"mantle":    "mantle",
}

// IconFetcher periodically discovers tokens without icons and fetches them from CDN sources
type IconFetcher struct {
	iconRepo *postgres.IconRepository

	ctx    context.Context
	cancel context.CancelFunc
	wg     sync.WaitGroup

	httpClient  *http.Client
	rateLimiter *rate.Limiter

	maxIconSize int64 // maximum icon file size in bytes
}

// NewIconFetcher creates a new icon fetcher service
func NewIconFetcher(iconRepo *postgres.IconRepository) *IconFetcher {
	ctx, cancel := context.WithCancel(context.Background())

	return &IconFetcher{
		iconRepo: iconRepo,
		ctx:      ctx,
		cancel:   cancel,
		httpClient: &http.Client{
			Timeout: 10 * time.Second,
		},
		rateLimiter: rate.NewLimiter(rate.Limit(5), 1), // 5 requests per second
		maxIconSize: 512 * 1024,                        // 512 KB
	}
}

// Start begins the icon fetcher background loop
func (f *IconFetcher) Start() error {
	logger.Info("Starting icon fetcher service")

	f.wg.Add(1)
	go f.fetchLoop()

	logger.Info("Icon fetcher service started")
	return nil
}

// Stop gracefully stops the icon fetcher
func (f *IconFetcher) Stop() {
	logger.Info("Stopping icon fetcher service")
	f.cancel()
	f.wg.Wait()
	logger.Info("Icon fetcher service stopped")
}

// fetchLoop runs periodically to discover and fetch missing token icons
func (f *IconFetcher) fetchLoop() {
	defer f.wg.Done()

	// Run immediately on start
	f.discoverAndFetch()

	ticker := time.NewTicker(5 * time.Minute)
	defer ticker.Stop()

	for {
		select {
		case <-f.ctx.Done():
			return
		case <-ticker.C:
			f.discoverAndFetch()
		}
	}
}

// discoverAndFetch finds tokens without icons and fetches them
func (f *IconFetcher) discoverAndFetch() {
	ctx, cancel := context.WithTimeout(f.ctx, 4*time.Minute)
	defer cancel()

	refs, err := f.iconRepo.GetTokensWithoutIcons(ctx, 500)
	if err != nil {
		logger.Error("Failed to get tokens without icons",
			logger.Err(err),
		)
		return
	}

	if len(refs) == 0 {
		logger.Debug("No tokens without icons found")
		return
	}

	count, err := f.iconRepo.CountIcons(ctx)
	if err != nil {
		logger.Warn("Failed to count existing icons", logger.Err(err))
	}

	logger.Info("Discovering token icons",
		logger.Int("tokens_to_fetch", len(refs)),
		logger.Int("existing_icons", count),
	)

	fetched := 0
	skipped := 0
	for _, ref := range refs {
		select {
		case <-f.ctx.Done():
			return
		default:
		}

		if err := f.fetchIcon(ref.Chain, ref.Address); err != nil {
			logger.Debug("Failed to fetch icon",
				logger.String("chain", ref.Chain),
				logger.String("address", ref.Address),
				logger.Err(err),
			)
			skipped++
		} else {
			fetched++
		}
	}

	logger.Info("Icon fetch cycle completed",
		logger.Int("fetched", fetched),
		logger.Int("skipped", skipped),
		logger.Int("total_attempted", len(refs)),
	)
}

// fetchIcon downloads and stores a token icon from its CDN source
func (f *IconFetcher) fetchIcon(chain, address string) error {
	// TON tokens need special handling via TonAPI REST API
	if chain == "ton" {
		return f.fetchTONIcon(address)
	}

	cdnURL := f.buildCDNURL(chain, address)
	if cdnURL == "" {
		return fmt.Errorf("no CDN URL for chain %s", chain)
	}

	return f.downloadAndStoreIcon(chain, address, cdnURL)
}

// fetchTONIcon fetches TON jetton icon via TonAPI v2 REST API (metadata.image)
func (f *IconFetcher) fetchTONIcon(address string) error {
	// Rate limit
	if err := f.rateLimiter.Wait(f.ctx); err != nil {
		return fmt.Errorf("rate limiter wait for ton/%s: %w", address, err)
	}

	// Step 1: Get jetton metadata from TonAPI v2
	apiURL := "https://tonapi.io/v2/jettons/" + address
	reqCtx, cancel := context.WithTimeout(f.ctx, 10*time.Second)
	defer cancel()

	req, err := http.NewRequestWithContext(reqCtx, http.MethodGet, apiURL, nil)
	if err != nil {
		return fmt.Errorf("create tonapi request for %s: %w", address, err)
	}

	resp, err := f.httpClient.Do(req)
	if err != nil {
		return fmt.Errorf("tonapi request for %s: %w", address, err)
	}
	defer resp.Body.Close()

	if resp.StatusCode == http.StatusNotFound {
		return f.storeNotFoundMarker("ton", address, apiURL)
	}
	if resp.StatusCode != http.StatusOK {
		return fmt.Errorf("tonapi status %d for %s", resp.StatusCode, address)
	}

	// Parse response to extract metadata.image
	var jettonResp struct {
		Metadata struct {
			Image string `json:"image"`
		} `json:"metadata"`
	}

	body, err := io.ReadAll(io.LimitReader(resp.Body, 64*1024)) // 64KB limit for JSON
	if err != nil {
		return fmt.Errorf("read tonapi body for %s: %w", address, err)
	}

	if err := json.Unmarshal(body, &jettonResp); err != nil {
		return fmt.Errorf("parse tonapi response for %s: %w", address, err)
	}

	imageURL := jettonResp.Metadata.Image
	if imageURL == "" {
		return f.storeNotFoundMarker("ton", address, apiURL)
	}

	// Skip IPFS/onchain URLs that we can't easily fetch
	if strings.HasPrefix(imageURL, "ipfs://") || strings.HasPrefix(imageURL, "data:") {
		return f.storeNotFoundMarker("ton", address, imageURL)
	}

	// Step 2: Download the actual image from metadata URL
	// Need another rate limiter wait since this is a second request
	if err := f.rateLimiter.Wait(f.ctx); err != nil {
		return fmt.Errorf("rate limiter wait for ton/%s image: %w", address, err)
	}

	return f.downloadAndStoreIcon("ton", address, imageURL)
}

// downloadAndStoreIcon downloads an icon from a URL and stores it in the database
func (f *IconFetcher) downloadAndStoreIcon(chain, address, cdnURL string) error {
	// Rate limit outgoing requests
	if err := f.rateLimiter.Wait(f.ctx); err != nil {
		return fmt.Errorf("rate limiter wait for %s/%s: %w", chain, address, err)
	}

	reqCtx, cancel := context.WithTimeout(f.ctx, 10*time.Second)
	defer cancel()

	req, err := http.NewRequestWithContext(reqCtx, http.MethodGet, cdnURL, nil)
	if err != nil {
		return fmt.Errorf("create request for %s/%s: %w", chain, address, err)
	}

	// Check if we already have ETag info for conditional fetch
	etag, lastMod, err := f.iconRepo.GetETagInfo(reqCtx, chain, address)
	if err != nil {
		logger.Debug("Failed to get etag info, proceeding without conditional headers",
			logger.String("chain", chain),
			logger.String("address", address),
			logger.Err(err),
		)
	}
	if etag != "" {
		req.Header.Set("If-None-Match", etag)
	}
	if lastMod != "" {
		req.Header.Set("If-Modified-Since", lastMod)
	}

	resp, err := f.httpClient.Do(req)
	if err != nil {
		return fmt.Errorf("download icon for %s/%s: %w", chain, address, err)
	}
	defer resp.Body.Close()

	// Handle 304 Not Modified
	if resp.StatusCode == http.StatusNotModified {
		return nil
	}

	// Skip 404/403 - icon not available at this source
	if resp.StatusCode == http.StatusNotFound || resp.StatusCode == http.StatusForbidden {
		return f.storeNotFoundMarker(chain, address, cdnURL)
	}

	if resp.StatusCode != http.StatusOK {
		return fmt.Errorf("unexpected status %d for %s/%s from %s", resp.StatusCode, chain, address, cdnURL)
	}

	// Validate content type
	contentType := resp.Header.Get("Content-Type")
	if !strings.HasPrefix(contentType, "image/") {
		return fmt.Errorf("unexpected content type %q for %s/%s", contentType, chain, address)
	}

	// Read with size limit for safety
	limitedReader := io.LimitReader(resp.Body, f.maxIconSize+1)
	data, err := io.ReadAll(limitedReader)
	if err != nil {
		return fmt.Errorf("read icon body for %s/%s: %w", chain, address, err)
	}

	if int64(len(data)) > f.maxIconSize {
		return fmt.Errorf("icon too large for %s/%s: %d bytes (max %d)", chain, address, len(data), f.maxIconSize)
	}

	// Store in database
	icon := &postgres.TokenIcon{
		Chain:        chain,
		Address:      address,
		IconData:     data,
		ContentType:  contentType,
		SourceURL:    cdnURL,
		ETag:         resp.Header.Get("ETag"),
		LastModified: resp.Header.Get("Last-Modified"),
		SizeBytes:    len(data),
	}

	if err := f.iconRepo.UpsertIcon(f.ctx, icon); err != nil {
		return fmt.Errorf("store icon for %s/%s: %w", chain, address, err)
	}

	logger.Debug("Fetched and stored icon",
		logger.String("chain", chain),
		logger.String("address", address),
		logger.Int("size_bytes", len(data)),
		logger.String("content_type", contentType),
	)

	return nil
}

// storeNotFoundMarker stores a minimal entry so we skip this token on future runs
func (f *IconFetcher) storeNotFoundMarker(chain, address, sourceURL string) error {
	icon := &postgres.TokenIcon{
		Chain:       chain,
		Address:     address,
		IconData:    []byte{}, // empty data indicates not found
		ContentType: "not_found",
		SourceURL:   sourceURL,
		SizeBytes:   0,
	}
	return f.iconRepo.UpsertIcon(f.ctx, icon)
}

// buildCDNURL constructs the CDN URL for a token icon based on chain and address
func (f *IconFetcher) buildCDNURL(chain, address string) string {
	switch chain {
	case "ton":
		return f.buildTONCDNURL(address)
	case "solana":
		return f.buildSolanaCDNURL(address)
	default:
		return f.buildEVMCDNURL(chain, address)
	}
}

// buildTONCDNURL builds CDN URL for TON tokens
func (f *IconFetcher) buildTONCDNURL(address string) string {
	// TON native token
	if address == "native" || address == "" || address == "EQAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAM9c" {
		return "https://ton.org/download/ton_symbol.png"
	}
	// TON jetton
	return "https://cache.tonapi.io/imgproxy/X/" + address + ".webp"
}

// buildSolanaCDNURL builds CDN URL for Solana tokens
func (f *IconFetcher) buildSolanaCDNURL(address string) string {
	// Solana native SOL
	if address == "native" || address == "" || address == "So11111111111111111111111111111111111111112" {
		return "https://raw.githubusercontent.com/solana-labs/token-list/main/assets/mainnet/So11111111111111111111111111111111111111112/logo.png"
	}
	// Solana SPL token
	return "https://raw.githubusercontent.com/solana-labs/token-list/main/assets/mainnet/" + address + "/logo.png"
}

// buildEVMCDNURL builds CDN URL for EVM chain tokens using TrustWallet assets
func (f *IconFetcher) buildEVMCDNURL(chain, address string) string {
	twChain, ok := chainNameMapping[chain]
	if !ok {
		return ""
	}

	// Convert to EIP-55 checksum address
	checksumAddr := common.HexToAddress(address).Hex()

	return "https://raw.githubusercontent.com/trustwallet/assets/master/blockchains/" + twChain + "/assets/" + checksumAddr + "/logo.png"
}
