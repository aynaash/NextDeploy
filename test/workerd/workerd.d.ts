// Types for the `workerd` npm package's entry (lib/main.js, CommonJS). Its
// module.exports has getters: `default` is the absolute path of the platform
// binary, `version` the package version.
declare module "workerd" {
  const workerd: { readonly default: string; readonly version: string; readonly compatibilityDate: string };
  export default workerd;
  export const version: string;
  export const compatibilityDate: string;
}
