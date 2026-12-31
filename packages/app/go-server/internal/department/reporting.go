package department

import (
	"context"
	"encoding/json"
	"maps"
	"slices"
)

func (m *mutation) reportingGraph(users []string) map[string][]string {
	leaders := make(map[string][]string)
	for _, user := range users {
		for _, a := range m.assignments[user] {
			if a.Leader {
				leaders[a.DepartmentID] = append(leaders[a.DepartmentID], user)
			}
		}
	}
	edges := make(map[string][]string)
	for _, user := range users {
		rows := m.assignments[user]
		i := slices.IndexFunc(rows, func(a assignment) bool { return a.Primary })
		if i < 0 {
			continue
		}
		primary := rows[i]
		id := primary.DepartmentID
		if primary.Leader {
			id = value(m.tree.nodes[id].Parent)
		}
		for ; id != ""; id = value(m.tree.nodes[id].Parent) {
			for _, leader := range leaders[id] {
				if user != leader {
					edges[user] = append(edges[user], leader)
				}
			}
			if len(edges[user]) > 0 {
				break
			}
		}
	}
	return edges
}

func validateReporting(ctx context.Context, db dbConnection, old, next *mutation) error {
	users := slices.Sorted(maps.Keys(next.assignments))
	before, after := old.reportingGraph(users), next.reportingGraph(users)
	chain := newCycle(users, before, after)
	if len(chain) == 0 {
		return nil
	}
	ids, err := json.Marshal(chain)
	if err != nil {
		return err
	}
	people, err := readPeople(ctx, db, ` AND u."id" IN (SELECT value FROM json_each(?))`, string(ids))
	if err != nil {
		return err
	}
	names := make(map[string]string, len(people))
	for _, p := range people {
		names[p.ID] = p.Name
	}
	for i, id := range chain {
		if name, exists := names[id]; exists {
			chain[i] = name
		}
	}
	return failure("REPORTING_CYCLE", object{"chain": chain})
}

// A pre-existing loop does not obstruct unrelated changes. Only a new edge
// inside a strongly connected component can introduce a reporting cycle.
func newCycle(users []string, before, after map[string][]string) []string {
	type edge struct{ from, to string }
	var added []edge
	for _, user := range users {
		for _, leader := range after[user] {
			if _, hadEdge := slices.BinarySearch(before[user], leader); !hadEdge {
				added = append(added, edge{user, leader})
			}
		}
	}
	if len(added) == 0 {
		return nil
	}
	reverse := make(map[string][]string)
	for from, targets := range after {
		for _, to := range targets {
			reverse[to] = append(reverse[to], from)
		}
	}
	type visit struct {
		id       string
		finished bool
	}
	var order []string
	seen := make(map[string]bool)
	for _, user := range users {
		stack := []visit{{id: user}}
		for len(stack) > 0 {
			v := stack[len(stack)-1]
			stack = stack[:len(stack)-1]
			if v.finished {
				order = append(order, v.id)
				continue
			}
			if seen[v.id] {
				continue
			}
			seen[v.id] = true
			stack = append(stack, visit{id: v.id, finished: true})
			for _, to := range after[v.id] {
				stack = append(stack, visit{id: to})
			}
		}
	}
	component := make(map[string]string, len(order))
	for i := len(order) - 1; i >= 0; i-- {
		root := order[i]
		stack := []string{root}
		for len(stack) > 0 {
			id := stack[len(stack)-1]
			stack = stack[:len(stack)-1]
			if component[id] != "" {
				continue
			}
			component[id] = root
			stack = append(stack, reverse[id]...)
		}
	}
	for _, e := range added {
		if component[e.from] != component[e.to] {
			continue
		}
		return cyclePath(e.from, e.to, after)
	}
	return nil
}

func cyclePath(from, to string, graph map[string][]string) []string {
	queue := []string{to}
	previous := map[string]string{to: to}
	for len(queue) > 0 {
		id := queue[0]
		queue = queue[1:]
		if id == from {
			break
		}
		for _, target := range graph[id] {
			if _, seen := previous[target]; seen {
				continue
			}
			previous[target] = id
			queue = append(queue, target)
		}
	}
	path := []string{from}
	for id := from; id != to; {
		id = previous[id]
		path = append(path, id)
	}
	path = append(path, from)
	slices.Reverse(path)
	return path
}
