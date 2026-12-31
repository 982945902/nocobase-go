package reporouter

import (
	"context"
	"fmt"
	"maps"
	"slices"

	"nocobase.local/server/internal/collection"
	"nocobase.local/server/internal/repoinput"
)

// ExecutePolicy binds a host-owned policy and applies it to a direct repository
// call. Direct calls use the repository's options and result without an HTTP envelope.
func ExecutePolicy(ctx context.Context, repository *collection.Collection, action repoinput.Action, policy Policy, input repoinput.Object) (any, error) {
	bound, err := bindPolicy(repository, policy, false)
	if err != nil {
		problem := repositoryError(repository, "INVALID_POLICY", "The repository policy is invalid.", nil)
		problem.Cause = err
		return nil, problem
	}
	req, scope, err := applyPolicy(repository, bound, action, input)
	if err != nil {
		return nil, err
	}
	allowed := action.AllowedOptions()
	for _, key := range slices.Sorted(maps.Keys(input)) {
		if !slices.Contains(allowed, key) {
			return nil, repositoryError(repository, "INVALID_AST", fmt.Sprintf("Unsupported Repository option: %s.", key), []any{key})
		}
	}
	result, err := repository.ExecuteScoped(ctx, req, scope)
	if err != nil {
		return nil, err
	}
	if isWrite(action) {
		return mutationData(action, result), nil
	}
	return result.Data, nil
}
