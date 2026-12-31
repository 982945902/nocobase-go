package approvals

import "nocobase.local/server/internal/script"

func CompileCondition(c script.Compiler, source string) (script.Program, error) {
	return c.Compile("expressions.ts", source+`
export function checkCondition({expression, values = {}, applicant = {}, steps = {}, relationKeys = {}}) {
 return conditionHolds(parseExpression(expression), {
   values, applicant, steps: new Map(Object.entries(steps)),
   relationKey: field => Object.hasOwn(relationKeys, field) ? relationKeys[field] : undefined,
 });
}
`, "checkCondition")
}
