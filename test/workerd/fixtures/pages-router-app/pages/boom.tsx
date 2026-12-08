export const getServerSideProps = async () => {
  throw new Error("boom-gssp");
};

export default function Boom() {
  return <main>never</main>;
}
