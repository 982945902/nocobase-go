export function cliInvocation() {
  return { command: 'nocobase', args: [] };
}

export function nocobaseCommand(args) {
  return { ...cliInvocation(), args: [...args] };
}
