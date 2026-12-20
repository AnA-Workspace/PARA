package catalog

import (
	"fmt"
	"iter"
	"slices"
	"strings"
)

const customPrefix = "para/custom/"

type logicalModel struct {
	ID          string
	Deployments []string
}

type customRoute struct {
	ID               string
	Candidates       []string
	AllowedCostTypes []string `yaml:"allowed_cost_types"`
	Strategy         string
}

type resolvedRoute struct {
	strategy string
	entries  []int // Indices into the immutable review slice, in declaration order.
}

// Aliases yields logical models followed by custom routes, in configuration order.
func (c *Config) Aliases() iter.Seq[string] { return slices.Values(c.aliases) }

// AliasStrategy distinguishes a configured alias from auto, pinned, and unknown IDs.
func (c *Config) AliasStrategy(id string) (string, bool) {
	route, ok := c.byAlias[id]
	return route.strategy, ok
}

func (c *Config) addAliases(models []logicalModel, routes []customRoute) error {
	if len(models)+len(routes) == 0 {
		return nil
	}
	c.byAlias = make(map[string]resolvedRoute, len(models)+len(routes))
	deployments := make(map[string]int)
	for i, entry := range c.review {
		if entry.Model != "" {
			deployments[entry.Provider+"/"+entry.Model] = i
		}
	}
	for i, model := range models {
		if !name.MatchString(model.ID) || c.byAlias[model.ID].strategy != "" || len(model.Deployments) == 0 {
			return fmt.Errorf("logical model %d: invalid or duplicate ID or empty deployments", i+1)
		}
		entries := make([]int, 0, len(model.Deployments))
		for j, deployment := range model.Deployments {
			index, ok := deployments[deployment]
			if !ok || c.review[index].logicalID != "" {
				return fmt.Errorf("logical model %d deployment %d: missing, duplicate or already assigned", i+1, j+1)
			}
			c.review[index].logicalID = model.ID
			entries = append(entries, index)
		}
		c.aliases = append(c.aliases, model.ID)
		c.byAlias[model.ID] = resolvedRoute{strategy: "ordered", entries: entries}
	}
	for i, route := range routes {
		suffix, ok := strings.CutPrefix(route.ID, customPrefix)
		if !ok || !name.MatchString(suffix) || c.byAlias[route.ID].strategy != "" || len(route.Candidates) == 0 {
			return fmt.Errorf("custom route %d: invalid or duplicate ID or empty candidates", i+1)
		}
		// All resolved deployments are V1 free cloud. Other costs have no
		// authorization or dispatch contract in this resolver yet.
		if !slices.Equal(route.AllowedCostTypes, []string{"free"}) {
			return fmt.Errorf("custom route %d: allowed_cost_types must be [free]", i+1)
		}
		strategy := route.Strategy
		switch strategy {
		case "":
			strategy = "ordered"
		case "ordered", "weighted":
		default:
			return fmt.Errorf("custom route %d: strategy must be ordered or weighted", i+1)
		}
		var entries []int
		seen := make(map[int]bool)
		for j, member := range route.Candidates {
			kind, id, _ := strings.Cut(member, ":")
			var indices []int
			switch kind {
			case "deployment":
				if index, ok := deployments[id]; ok {
					indices = []int{index}
				}
			case "model":
				if name.MatchString(id) { // Custom aliases cannot be nested.
					indices = c.byAlias[id].entries
				}
			}
			if len(indices) == 0 {
				return fmt.Errorf("custom route %d candidate %d: expected a declared deployment or logical model", i+1, j+1)
			}
			for _, index := range indices {
				if seen[index] {
					return fmt.Errorf("custom route %d candidate %d: duplicate deployment after expansion", i+1, j+1)
				}
				seen[index] = true
				entries = append(entries, index)
			}
		}
		c.aliases = append(c.aliases, route.ID)
		c.byAlias[route.ID] = resolvedRoute{strategy: strategy, entries: entries}
	}
	return nil
}
