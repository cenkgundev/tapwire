package daemon

import (
	"encoding/json"
	"strings"
)

// Tree matches the compact JSON snapshot produced by Daemon.java.
type Tree struct {
	Seq   int64  `json:"seq"`
	TS    int64  `json:"ts"`
	Pkg   string `json:"pkg"`
	Nodes []Node `json:"nodes"`
}

// Node represents a single UI element in the accessibility snapshot.
type Node struct {
	ID         string `json:"id"`
	Cls        string `json:"cls"`
	Text       string `json:"t"`
	Desc       string `json:"d"`
	Bounds     [4]int `json:"b"`
	CX         int    `json:"cx"`
	CY         int    `json:"cy"`
	Clickable  bool   `json:"c"`
	Editable   bool   `json:"e"`
	Scrollable bool   `json:"s"`
	Visible    bool   `json:"v"`
}

// ParseTree unmarshals a compact JSON snapshot into a Tree.
func ParseTree(data []byte) (*Tree, error) {
	var t Tree
	if err := json.Unmarshal(data, &t); err != nil {
		return nil, err
	}
	return &t, nil
}

// FindNode searches tree for a node matching query.
// Queries starting with '#' match the node's short resource ID;
// all other queries match text ('t') or content description ('d') case-insensitively.
// Exact matches rank above substring matches, and visible/clickable nodes are preferred.
func FindNode(tree *Tree, query string) (*Node, bool) {
	if tree == nil {
		return nil, false
	}
	q := strings.TrimSpace(query)
	if q == "" {
		return nil, false
	}

	byID := strings.HasPrefix(q, "#")
	needle := strings.ToLower(q)
	if byID {
		needle = strings.ToLower(strings.TrimPrefix(q, "#"))
		if needle == "" {
			return nil, false
		}
	}

	bestIdx := -1
	bestScore := -1

	for i := range tree.Nodes {
		n := &tree.Nodes[i]
		matchRank := 0
		if byID {
			idLower := strings.ToLower(n.ID)
			if idLower == needle {
				matchRank = 2
			} else if idLower != "" && strings.Contains(idLower, needle) {
				matchRank = 1
			}
		} else {
			tLower := strings.ToLower(n.Text)
			dLower := strings.ToLower(n.Desc)
			if tLower == needle || dLower == needle {
				matchRank = 2
			} else if strings.Contains(tLower, needle) || strings.Contains(dLower, needle) {
				matchRank = 1
			}
		}
		if matchRank == 0 {
			continue
		}

		score := matchRank * 10
		if n.Visible {
			score += 100
		}
		if n.Clickable {
			score += 2
		}
		if score > bestScore {
			bestScore = score
			bestIdx = i
		}
	}

	if bestIdx < 0 {
		return nil, false
	}
	return &tree.Nodes[bestIdx], true
}
