package handler

import (
	"errors"
	"fmt"
	"net"
	"strings"

	"goProxy/internal/cache"
	"goProxy/internal/config"
	"goProxy/internal/logging"

	lru "github.com/hashicorp/golang-lru/v2"
	explru "github.com/hashicorp/golang-lru/v2/expirable"
)

var errUncachedRuleIP = errors.New("rule IP is not in the DNS cache")

type ProxyDecisionResult struct {
	Proxy     string
	RuleName  string
	MatchType string // "host", "ip", "invert", or "default"
}

type ProxyDecision struct {
	config    *config.ProxyConfig
	cache     *cache.CacheManager
	hostCache *lru.Cache[string, ProxyDecisionResult]
	ipCache   *explru.LRU[string, ProxyDecisionResult]
	logger    *logging.Logger
}

func NewProxyDecision(config *config.ProxyConfig, cacheManager *cache.CacheManager, logger *logging.Logger) *ProxyDecision {
	hostCache, _ := lru.New[string, ProxyDecisionResult](1000)
	ipCache := explru.NewLRU[string, ProxyDecisionResult](1000, nil, cache.IPResolutionTTL)

	return &ProxyDecision{
		config:    config,
		cache:     cacheManager,
		hostCache: hostCache,
		ipCache:   ipCache,
		logger:    logger,
	}
}

func (d *ProxyDecision) matchesGlob(pattern, s string) bool {
	if pattern == s {
		return true
	}

	g, err := d.cache.GetGlob(pattern)
	if err != nil {
		return false
	}

	return g.Match(s)
}

func (d *ProxyDecision) GetProxyForHost(host string) (proxyURL string, decision ProxyDecisionResult, err error) {
	host = strings.TrimSuffix(strings.ToLower(strings.TrimSpace(host)), ".")
	decision = d.getProxyDecision(host)
	var exists bool
	proxyURL, exists = d.config.Proxies[decision.Proxy]
	if !exists {
		err = fmt.Errorf("proxy key '%s' not found in proxies map", decision.Proxy)
	}
	return
}

func (d *ProxyDecision) cachedProxyForHost(host string) (string, bool) {
	host = strings.TrimSuffix(strings.ToLower(strings.TrimSpace(host)), ".")
	result, known := d.evaluateRules(host, func(host string) ([]net.IP, error) {
		if ips, ok := d.cache.LookupCachedHost(host); ok {
			return ips, nil
		}
		return nil, errUncachedRuleIP
	})
	proxyURL, exists := d.config.Proxies[result.Proxy]
	return proxyURL, known && exists
}

func (d *ProxyDecision) getProxyDecision(host string) ProxyDecisionResult {
	if result, exists := d.hostCache.Get(host); exists {
		d.logger.Debug("Host cache hit for %s: proxy=%s, rule=%s", host, result.Proxy, result.RuleName)
		return result
	}

	if result, exists := d.ipCache.Get(host); exists {
		d.logger.Debug("IP cache hit for %s: proxy=%s, rule=%s", host, result.Proxy, result.RuleName)
		return result
	}

	result, _ := d.evaluateRules(host, d.cache.ResolveHost)

	switch result.MatchType {
	case "ip":
		d.ipCache.Add(host, result)
	default:
		d.hostCache.Add(host, result)
	}

	return result
}

func (d *ProxyDecision) evaluateRules(host string, resolve func(string) ([]net.IP, error)) (ProxyDecisionResult, bool) {
OuterLoop:
	for _, rule := range d.config.Rules {
		matchFound := false
		matchType := ""
		parsedHosts := rule.GetParsedHosts()
		parsedIps := rule.GetParsedIps()
		indexedPositive, indexedNegative := rule.MatchIndexedHost(host)
		if indexedNegative {
			d.logger.Debug("Rule '%s' negated by indexed host rule for host '%s'. Skipping rule.", rule.Name, host)
			continue OuterLoop
		}
		if indexedPositive {
			matchFound = true
			matchType = "host"
			d.logger.Debug("Rule '%s' match: target '%s' matched indexed host rule", rule.Name, host)
		}

		for _, pattern := range parsedHosts {
			isNegation := strings.HasPrefix(pattern, "!")
			actualPattern := strings.TrimPrefix(pattern, "!")

			if d.matchesGlob(actualPattern, host) {
				if isNegation {
					d.logger.Debug("Rule '%s' negated by host pattern '%s' for host '%s'. Skipping rule.", rule.Name, pattern, host)
					continue OuterLoop
				}
				d.logger.Debug("Rule '%s' match: target '%s', pattern '%s'", rule.Name, host, actualPattern)
				matchFound = true
				matchType = "host"
			}
		}

		var targetIPs []net.IP
		var targetErr error
		unknownMatch, unknownExclusion := false, false
		for _, ipPattern := range parsedIps {
			isNegation := strings.HasPrefix(ipPattern, "!")
			if matchFound && !isNegation {
				continue
			}
			if targetIPs == nil && targetErr == nil {
				targetIPs, targetErr = resolve(host)
				if targetErr != errUncachedRuleIP && (targetErr != nil || len(targetIPs) == 0) {
					break
				}
				if targetErr == nil {
					d.logger.Debug("Resolved target host %s to %v", host, targetIPs)
				}
			}
			matches, err := false, targetErr
			if err == nil {
				matches, err = d.checkIPMatch(strings.TrimPrefix(ipPattern, "!"), targetIPs, resolve)
			}
			if err == errUncachedRuleIP {
				if isNegation {
					unknownExclusion = true
				} else {
					unknownMatch = true
				}
				continue
			}
			if !matches {
				continue
			}
			if isNegation {
				d.logger.Debug("Rule '%s' negated by IP pattern '%s' for host '%s'. Skipping rule.", rule.Name, ipPattern, host)
				continue OuterLoop
			}
			d.logger.Debug("Rule '%s' match: target '%s', pattern '%s'", rule.Name, host, ipPattern)
			matchFound = true
			matchType = "ip"
		}

		// A matching exclusion skips the rule above, even if an earlier
		// IP pattern depended on a DNS answer absent from the cache.
		if matchFound && unknownExclusion || !matchFound && unknownMatch {
			return ProxyDecisionResult{}, false
		}
		if matchFound {
			return ProxyDecisionResult{
				Proxy:     rule.Proxy,
				RuleName:  rule.Name,
				MatchType: matchType,
			}, true
		}
	}

	return ProxyDecisionResult{
		Proxy:     d.config.DefaultProxy,
		RuleName:  "default",
		MatchType: "default",
	}, true
}

func (d *ProxyDecision) checkIPMatch(pattern string, targetIPs []net.IP, resolve func(string) ([]net.IP, error)) (bool, error) {
	if ipNet, err := d.cache.GetCIDRNet(pattern); err == nil {
		for _, tip := range targetIPs {
			if ipNet.Contains(tip) {
				return true, nil
			}
		}
		return false, nil
	}

	ruleIPs, err := resolve(pattern)
	if err == nil {
		for _, rip := range ruleIPs {
			for _, tip := range targetIPs {
				if rip.Equal(tip) {
					return true, nil
				}
			}
		}
	} else if err != errUncachedRuleIP {
		d.logger.Debug("Failed to resolve domain rule '%s': %v", pattern, err)
	}
	return false, err
}
