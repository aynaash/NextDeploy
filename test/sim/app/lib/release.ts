import data from "../release.json";

// RELEASE is the release the simulator built. Pages print it as
// "sim-release:<id>" so a visitor can tell which build answered.
export const RELEASE: string = data.release;
export const RELEASE_MARK = `sim-release:${RELEASE}`;
