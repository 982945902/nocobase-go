package organization

import (
	"bytes"
	"context"
	"database/sql"
	"encoding/json"
	"fmt"
	"math"
	"strings"
	"time"
	"unicode"

	"nocobase.local/server/internal/migration"
)

type peopleBindingPerson struct {
	ID       string  `json:"id"`
	Name     string  `json:"name"`
	Username *string `json:"username,omitempty"`
	Email    string  `json:"email"`
}

type peopleBindingAccount struct {
	peopleBindingPerson
	EmailVerified bool       `json:"emailVerified"`
	DisabledAt    *time.Time `json:"disabledAt"`
	Kind          string     `json:"kind"`
	Description   *string    `json:"description"`
	CreatedAt     time.Time  `json:"createdAt"`
	UpdatedAt     time.Time  `json:"updatedAt"`
}

type peopleBindingPage[T any] struct {
	Items    []T   `json:"items"`
	Total    int   `json:"total"`
	Page     int64 `json:"page"`
	PageSize int64 `json:"pageSize"`
}

// People supplies the Organization plugin's Authentication directory reads on the caller's PostgreSQL connection.
func People(ctx context.Context, conn migration.Conn, method string, input json.RawMessage) (any, error) {
	switch method {
	case "findPeopleByIds":
		var options struct {
			UserIDs []string `json:"userIds"`
		}
		if err := json.Unmarshal(input, &options); err != nil {
			return nil, err
		}
		if len(options.UserIDs) == 0 {
			return []peopleBindingPerson{}, nil
		}
		return readBindingPeople(ctx, conn, `WITH requested AS (
			SELECT id, MIN(ordinality) AS ordinal
			FROM json_array_elements_text($1::json) WITH ORDINALITY AS ids(id, ordinality)
			GROUP BY id
		) `+personColumns+` FROM requested JOIN "user" u ON u."id"=requested.id
			WHERE u."kind"='person' AND u."deleted_at" IS NULL
			ORDER BY requested.ordinal`, bindTextList(postgresDialect, options.UserIDs))
	case "listPeople", "countPeople":
		var options struct {
			Search         string   `json:"search"`
			ExcludeUserIDs []string `json:"excludeUserIds"`
			Page           float64  `json:"page"`
			PageSize       float64  `json:"pageSize"`
		}
		if len(input) > 0 {
			if err := json.Unmarshal(input, &options); err != nil {
				return nil, err
			}
		}
		filter, args := peopleBindingFilter(options.Search, options.ExcludeUserIDs)
		total, err := personCount(ctx, conn, filter, args...)
		if err != nil {
			return nil, err
		}
		if method == "countPeople" {
			return total, nil
		}
		page := peopleBindingPage[peopleBindingPerson]{
			Items:    []peopleBindingPerson{},
			Total:    total,
			Page:     peopleBindingPositiveInteger(options.Page, 1),
			PageSize: min(peopleBindingPositiveInteger(options.PageSize, 20), 100),
		}
		offset := (page.Page - 1) * page.PageSize
		if offset < int64(total) {
			query := personColumns + livePeople + filter + fmt.Sprintf(` ORDER BY u."name",u."id" LIMIT $%d OFFSET $%d`, len(args)+1, len(args)+2)
			page.Items, err = readBindingPeople(ctx, conn, query, append(args, page.PageSize, offset)...)
			if err != nil {
				return nil, err
			}
		}
		return page, nil
	case "list":
		return listBindingAccounts(ctx, conn, input)
	default:
		return nil, fmt.Errorf("unsupported organization people method %q", method)
	}
}

func readBindingPeople(ctx context.Context, conn migration.Conn, query string, args ...any) ([]peopleBindingPerson, error) {
	items := []peopleBindingPerson{}
	err := walkRows(ctx, conn, query, func(rows *sql.Rows) error {
		var person peopleBindingPerson
		if err := rows.Scan(&person.ID, &person.Name, &person.Username, &person.Email); err != nil {
			return err
		}
		items = append(items, person)
		return nil
	}, args...)
	return items, err
}

var peopleBindingSearchEscaper = strings.NewReplacer("!", "!!", "%", "!%", "_", "!_")

func peopleBindingFilter(search string, exclusions []string) (string, []any) {
	var filter string
	var args []any
	search = strings.TrimFunc(search, func(r rune) bool {
		return r == '\uFEFF' || (r != '\u0085' && unicode.IsSpace(r))
	})
	if search != "" {
		filter = ` AND (LOWER(u."name") LIKE LOWER($1) ESCAPE '!' OR LOWER(u."username") LIKE LOWER($1) ESCAPE '!' OR LOWER(u."email") LIKE LOWER($1) ESCAPE '!')`
		args = append(args, "%"+peopleBindingSearchEscaper.Replace(search)+"%")
	}
	if len(exclusions) != 0 {
		filter += fmt.Sprintf(` AND u."id" NOT IN (SELECT json_array_elements_text($%d::json))`, len(args)+1)
		args = append(args, bindTextList(postgresDialect, exclusions))
	}
	return filter, args
}

func peopleBindingPositiveInteger(value float64, fallback int64) int64 {
	if value < 1 || value > (1<<53)-1 || value != math.Trunc(value) {
		return fallback
	}
	return int64(value)
}

func listBindingAccounts(ctx context.Context, conn migration.Conn, input json.RawMessage) (any, error) {
	var options struct {
		Kind     string   `json:"kind"`
		UserIDs  []string `json:"userIds"`
		PageSize float64  `json:"pageSize"`
	}
	decoder := json.NewDecoder(bytes.NewReader(input))
	decoder.DisallowUnknownFields()
	if err := decoder.Decode(&options); err != nil {
		return nil, err
	}
	if options.Kind != "person" || options.UserIDs == nil {
		return nil, fmt.Errorf("organization people list requires kind person and userIds")
	}
	page := peopleBindingPage[peopleBindingAccount]{
		Items:    []peopleBindingAccount{},
		Page:     1,
		PageSize: min(peopleBindingPositiveInteger(options.PageSize, 20), 100),
	}
	if len(options.UserIDs) == 0 {
		return page, nil
	}
	const filter = ` AND u."id" IN (SELECT json_array_elements_text($1::json))`
	ids := bindTextList(postgresDialect, options.UserIDs)
	total, err := personCount(ctx, conn, filter, ids)
	if err != nil {
		return nil, err
	}
	page.Total = total
	if total == 0 {
		return page, nil
	}
	const columns = personColumns + `,u."email_verified",u."disabled_at",NULLIF(u."description",''),u."created_at",u."updated_at"`
	err = walkRows(ctx, conn, columns+livePeople+filter+` ORDER BY u."created_at" DESC,u."id" LIMIT $2`, func(rows *sql.Rows) error {
		account := peopleBindingAccount{Kind: "person"}
		if err := rows.Scan(&account.ID, &account.Name, &account.Username, &account.Email, &account.EmailVerified,
			&account.DisabledAt, &account.Description, &account.CreatedAt, &account.UpdatedAt); err != nil {
			return err
		}
		page.Items = append(page.Items, account)
		return nil
	}, ids, page.PageSize)
	if err != nil {
		return nil, err
	}
	return page, nil
}
