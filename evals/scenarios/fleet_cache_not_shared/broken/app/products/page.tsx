export const revalidate = 3600;

export default function Products() {
  return <main>Products, rebuilt at {new Date().toISOString()}</main>;
}
