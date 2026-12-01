import clsx from "clsx";
export default function Page() {
  return <main className={clsx("a", { b: true })}>hello</main>;
}
