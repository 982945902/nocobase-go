package department

import (
	"cmp"
	"slices"
	"time"
)

func (s service) removeDepartment(r request) (any, error) {
	in, err := readBody[removeInput](r, false)
	if err != nil {
		return nil, err
	}
	if err := in.validate(); err != nil {
		return nil, err
	}
	id := r.PathValue("departmentId")
	return s.mutate(r, mutationTarget{department: id}, func(_ dbConnection, m *mutation) (any, error) { return nil, m.remove(id, in) })
}

func (m *mutation) remove(id string, in removeInput) error {
	if !m.tree.active(id) {
		return failure("NOT_FOUND", nil)
	}
	for _, n := range m.tree.nodes {
		if n.Deleted == nil && value(n.Parent) == id {
			return failure("DEPARTMENT_HAS_CHILDREN", nil)
		}
	}
	var rows []assignment
	ids := make(map[string]bool)
	for _, a := range m.rows {
		if a.DepartmentID != id {
			continue
		}
		rows = append(rows, a)
		ids[a.ID] = true
	}
	if len(rows) != *in.Members.Expected.Count || membersVersion(rows) != *in.Members.Expected.Version {
		return failure("MEMBERS_CHANGED", nil)
	}
	validate := func(to string) error {
		if to != "" && (to == id || !m.tree.active(to)) {
			return failure("REFERENCED_RESOURCE_NOT_FOUND", nil)
		}
		return nil
	}
	if err := validate(in.Members.Default.department); err != nil {
		return err
	}
	if err := validate(in.Records.Department.value); err != nil {
		return err
	}
	overrides := make(map[string]disposition)
	for _, g := range in.Members.Groups {
		if err := validate(g.To.department); err != nil {
			return err
		}
		for _, key := range g.Assignments {
			if !ids[key] {
				return failure("REFERENCED_RESOURCE_NOT_FOUND", nil)
			}
			if overrides[key].present {
				return failure("INVALID_INPUT", nil)
			}
			overrides[key] = g.To
		}
	}
	for _, a := range rows {
		to := overrides[a.ID]
		if !to.present {
			to = in.Members.Default
		}
		if !to.present {
			return failure("MEMBER_DISPOSITION_REQUIRED", object{"count": len(rows) - len(overrides)})
		}
		members := m.assignments[a.UserID]
		remaining := slices.DeleteFunc(members, func(row assignment) bool { return row.DepartmentID == id })
		if to.department == "" {
			if a.Primary && len(remaining) > 0 {
				oldest := slices.MinFunc(remaining, compareAssignmentAge)
				i := slices.IndexFunc(remaining, func(row assignment) bool { return row.ID == oldest.ID })
				remaining[i].Primary = true
			}
		} else {
			i := slices.IndexFunc(remaining, func(row assignment) bool { return row.DepartmentID == to.department })
			if i >= 0 {
				remaining[i].Primary = remaining[i].Primary || a.Primary
				if remaining[i].JobTitleID == nil {
					remaining[i].JobTitleID = a.JobTitleID
				}
			} else {
				remaining = append(remaining, assignment{UserID: a.UserID, DepartmentID: to.department, JobTitleID: a.JobTitleID, Primary: a.Primary})
			}
			m.transferred[a.UserID] = true
		}
		m.assignments[a.UserID] = remaining
	}
	n := m.tree.nodes[id]
	n.Deleted, n.Disposition = &m.stamp, &in.Records.Mode
	if in.Records.Mode == "transfer" {
		n.Recipient = &in.Records.Department.value
	}
	m.tree.nodes[id] = n
	m.structure[id] = true
	return nil
}

func compareAssignmentAge(a, b assignment) int {
	if a.Started != b.Started {
		at, aOK := parseStart(a.Started)
		bt, bOK := parseStart(b.Started)
		if aOK && bOK {
			if n := at.Compare(bt); n != 0 {
				return n
			}
		}
	}
	return cmp.Compare(a.ID, b.ID)
}

func parseStart(raw string) (time.Time, bool) {
	for _, format := range []string{time.RFC3339Nano, "2006-01-02 15:04:05.999999999Z07:00", "2006-01-02 15:04:05.999999999", "2006-01-02T15:04:05.999999999", "2006-01-02"} {
		if t, err := time.Parse(format, raw); err == nil {
			return t, true
		}
	}
	return time.Time{}, false
}
