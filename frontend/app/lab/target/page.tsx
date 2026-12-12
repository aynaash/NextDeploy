export const dynamic = "force-dynamic";
export const metadata = { title: "Target" };

export default async function LabTargetPage({
  searchParams,
}: {
  searchParams: Promise<{ matched?: string }>;
}) {
  const { matched } = await searchParams;
  return (
    <>
      <h1 className="text-lg text-white mb-4">target</h1>
      <p data-lab="matched">{matched ?? "(direct)"}</p>
    </>
  );
}
