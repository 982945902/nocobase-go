package tsroutes

import (
	"fmt"
	"strings"
)

// demoConfigurationModule redirects storage without replacing the configuration service.
func demoConfigurationModule(text string) (string, error) {
	replacements := []struct {
		name, original, bound string
	}{
		{
			name: "initialize",
			original: `    if (await this.row()) return;
    try {
      await this.database
        .query()
        .insertInto('demoModeConfiguration')
        .values({
          id: 'default',
          revision: 0,
          value: JSON.stringify({ collections: [], mocks: {} }),
        })
        .execute();
    } catch (error) {
      if (!(await this.row())) throw error;
    }`,
			bound: `    if (!(await this.row())) throw new Error('Demo configuration has not been initialized.');`,
		},
		{
			name: "row",
			original: `    return this.database
      .query()
      .selectFrom('demoModeConfiguration')
      .selectAll()
      .where('id', '=', 'default')
      .executeTakeFirst<Stored>();`,
			bound: `    return demoCall('configuration.row');`,
		},
		{
			name:     "save value",
			original: `    let value: unknown = input;
`,
		},
		{
			name:     "mock merge",
			original: `      value = { ...current.mocks, ...(input as object) };
`,
		},
		{
			name: "save",
			original: `    const updated = {
      collections: current.collections,
      mocks: current.mocks,
      chat: current.chat,
      [section]: value,
    };
    const result = await this.database
      .query()
      .updateTable('demoModeConfiguration')
      .set({ revision: expectedRevision + 1, value: JSON.stringify(updated) })
      .where('id', '=', 'default')
      .where('revision', '=', expectedRevision)
      .execute();
    if (result.updatedCount !== 1)
      throw demoDataError(
        'DEMO_CONFIGURATION_CONFLICT',
        'The configuration changed. Reload before saving.',
        'ALREADY_EXISTS',
      );`,
			bound: `    demoCall('configuration.save', { section, expectedRevision, value: input });`,
		},
	}
	for _, replacement := range replacements {
		if strings.Count(text, replacement.original) != 1 {
			return "", fmt.Errorf("demo configuration source changed at %s", replacement.name)
		}
		text = strings.Replace(text, replacement.original, replacement.bound, 1)
	}
	return "import { demoCall } from 'nocobase-tsroutes:demo';\n" + text, nil
}
