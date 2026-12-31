// Oclif's filesystem validators and development-only commands may import stat.
// There is no filesystem implementation in a deployed CLI.
export async function stat() {
  throw new Error('The deployed Go CLI cannot use stat.');
}
