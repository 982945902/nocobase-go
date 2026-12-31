package snapshot

import "slices"

// The Organization template replaces the Department plugin. The department_id
// field and index on user belong to Users and remain in both profiles.
type Profile struct {
	Organization bool
}

func (p Profile) Migrations(rows []Migration) []Migration {
	if !p.Organization {
		return rows
	}
	return slices.DeleteFunc(slices.Clone(rows), func(m Migration) bool {
		return m.Package == "@nocobase/app-plugin-department"
	})
}

func (p Profile) Select(data Snapshot) Snapshot {
	if !p.Organization {
		return data
	}
	data.Migrations = p.Migrations(data.Migrations)
	data.Schema = slices.DeleteFunc(slices.Clone(data.Schema), func(obj Object) bool {
		table := obj.Table
		if obj.Type == "table" {
			table = obj.Name
		}
		switch table {
		case "departments", "department_assignments", "department_job_titles", "department_scope_entries":
			return true
		}
		return false
	})
	data.Collections = slices.DeleteFunc(slices.Clone(data.Collections), func(c Collection) bool {
		switch c.Name {
		case "departments", "departmentAssignments", "departmentJobTitles", "departmentScopeEntries":
			return true
		}
		return false
	})
	return data
}
