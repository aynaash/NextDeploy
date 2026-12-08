import type { GetStaticPaths, GetStaticProps } from "next";

type Props = { id: string };

export const getStaticPaths: GetStaticPaths = async () => ({ paths: [{ params: { id: "1" } }], fallback: "blocking" });

export const getStaticProps: GetStaticProps<Props> = async (ctx) => {
  const id = String(ctx.params?.id ?? "");
  if (id === "404") return { notFound: true };
  return { props: { id }, revalidate: 60 };
};

export default function ISR({ id }: Props) {
  return <main>{`PAGES-ISR id=${id}`}</main>;
}
