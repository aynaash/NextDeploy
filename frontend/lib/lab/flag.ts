// The /lab routes exist for NextDeploy's differential test (proxy rules,
// rewrites, redirects, has/missing matches, revalidateTag). They answer 404
// unless NEXTDEPLOY_LAB=1 is set at runtime, so production nextdeploy.org is
// unchanged unless someone turns them on.
export function labRoutesEnabled(): boolean {
  return process.env.NEXTDEPLOY_LAB === "1";
}
