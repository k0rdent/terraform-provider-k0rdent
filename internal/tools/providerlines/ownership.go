package main

import (
	"cmp"
	"maps"
	"path"
	"slices"
	"strings"
)

type shares [3]float64

const (
	resource = iota
	dataSource
	otherObject
	unseeded
)

func ownerSeed(name string) int {
	name = strings.ToLower(name)
	switch {
	case strings.HasPrefix(name, "list_"), strings.HasPrefix(name, "action_"), strings.HasPrefix(name, "function_"), strings.Contains(name, "ephemeral"):
		return otherObject
	case strings.Contains(name, "data_source"), strings.Contains(name, "datasource"):
		return dataSource
	case strings.Contains(name, "resource"):
		return resource
	default:
		return unseeded
	}
}

type ownerName struct{ scope, name string }

type ownershipIndex struct {
	local     map[ownerName]int
	qualified map[ownerName][]int
}

func indexDeclarations(files []sourceFile) ownershipIndex {
	index := ownershipIndex{map[ownerName]int{}, map[ownerName][]int{}}
	for i, file := range files {
		pkg := path.Base(file.dir)
		for _, name := range file.names {
			local := ownerName{file.dir, name}
			if _, found := index.local[local]; !found {
				index.local[local] = i
				key := ownerName{pkg, name}
				index.qualified[key] = append(index.qualified[key], i)
			}
		}
	}
	return index
}

type userEdge struct{ user, uses int }

func ownershipEdges(files []sourceFile) [][]userEdge {
	// Only counted declarations supply names, references, and receiver links.
	// Edits confined to other buckets cannot redistribute existing CRUD lines.
	index := indexDeclarations(files)
	users := make([]map[int]int, len(files))
	add := func(owner, user, uses int) {
		if users[owner] == nil {
			users[owner] = map[int]int{}
		}
		users[owner][user] += uses
	}
	for user, file := range files {
		if !file.support {
			index.addUses(files, user, add)
		}
		for _, recv := range file.receivers {
			if host, found := index.local[ownerName{file.dir, recv}]; found && host != user && !files[host].support {
				add(user, host, 10000)
			}
		}
	}
	edges := make([][]userEdge, len(files))
	for owner, weights := range users {
		ordered := slices.SortedFunc(maps.Keys(weights), func(a, b int) int { return strings.Compare(files[a].Path, files[b].Path) })
		for _, user := range ordered {
			edges[owner] = append(edges[owner], userEdge{user, weights[user]})
		}
	}
	return edges
}

// Each occurrence can refer to a local name and to an exported name in another directory.
func (index ownershipIndex) addUses(files []sourceFile, user int, add func(int, int, int)) {
	file := files[user]
	for _, match := range reference.FindAllStringSubmatch(file.text, -1) {
		prefix, pkg, exported, local := match[1], match[2], match[3], cmp.Or(match[2], match[4])
		if owner, found := index.local[ownerName{file.dir, local}]; found && owner != user && prefix != "." {
			add(owner, user, 1)
		}
		for _, owner := range index.qualified[ownerName{pkg, exported}] {
			if files[owner].dir != file.dir {
				add(owner, user, 1)
			}
		}
	}
}

func allocate(files []sourceFile) []shares {
	edges := ownershipEdges(files)
	weights := make([]shares, len(files))
	for i, file := range files {
		if file.seed != unseeded {
			weights[i][file.seed] = 1
		}
	}
	// Each pass sees earlier files' new shares and later files' old shares.
	for range 60 {
		for i, file := range files {
			if !file.support && file.seed == unseeded {
				weights[i] = updateWeight(weights[i], edges[i], weights)
			}
		}
	}
	return weights
}

func updateWeight(prior shares, edges []userEdge, weights []shares) shares {
	var next shares
	for _, edge := range edges {
		for i, weight := range weights[edge.user] {
			// Round the product separately to match the classifier on all CPUs.
			next[i] += float64(weight * float64(edge.uses))
		}
	}
	total := compensatedSum(next)
	if total == 0 {
		return prior
	}
	for i := range next {
		next[i] /= total
	}
	return next
}

func compensatedSum(row shares) float64 {
	sum, correction := row[0], 0.0
	for _, term := range row[1:] {
		next := sum + term
		if sum >= term {
			correction += (sum - next) + term
		} else {
			correction += (term - next) + sum
		}
		sum = next
	}
	return sum + correction
}
