import type { GetServerSideProps } from "next";

type Props = { q: string; locale: string };

export const getServerSideProps: GetServerSideProps<Props> = async (ctx) => {
  ctx.res.setHeader("x-ssr", "1");
  return { props: { q: String(ctx.query.q ?? ""), locale: ctx.locale ?? "none" } };
};

export default function SSR({ q, locale }: Props) {
  return <main>{`PAGES-SSR q=${q} locale=${locale}`}</main>;
}
