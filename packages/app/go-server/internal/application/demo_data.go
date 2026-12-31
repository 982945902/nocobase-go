package application

import "nocobase.local/server/internal/demomode"

// DemoData returns the demo mode service from the running application.
func (a *Application) DemoData() *demomode.Service { return a.demo }
