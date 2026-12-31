package mcp

func tools(readOnly bool) []object {
	read := func(name, title, description string, fields object) object {
		return object{
			"name": name, "title": title, "description": description,
			"inputSchema": object{"type": "object", "properties": fields},
			"annotations": object{"readOnlyHint": true, "openWorldHint": false},
		}
	}
	return []object{
		read("list_modules", "List modules", "Lists the modules of this application you can use through MCP, with how many actions each has. Start here, then call list_actions for the modules you need.", object{
			"query": object{"type": "string", "description": "Only modules whose id, name or description contains this text."},
		}),
		read("list_actions", "List actions", "Lists the actions you can invoke, with each one's full input schema (JSON Schema). Give modules, a query, or both; at most 50 actions are returned, so narrow the query when the result is truncated.", object{
			"modules": object{"type": "array", "items": object{"type": "string"}, "description": "Module ids from list_modules."},
			"query":   object{"type": "string", "description": "Only actions whose id, summary or description contains this text."},
		}),
		{
			"name": "invoke_action", "title": "Invoke an action",
			"description": "Invokes one action from list_actions with your own permissions. input must match the action's inputSchema. Actions marked destructive remove or reset data: confirm with the user first.",
			"inputSchema": object{"type": "object", "properties": object{
				"actionId": object{"type": "string", "description": "The actionId from list_actions."},
				"input":    object{"type": "object", "description": "The action's input, as its inputSchema describes.", "additionalProperties": true},
			}, "required": []string{"actionId"}},
			"annotations": object{"readOnlyHint": readOnly, "destructiveHint": !readOnly, "openWorldHint": false},
		},
	}
}
