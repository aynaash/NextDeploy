import { LazyLoader } from "../../components/lazy-loader";
import { RELEASE_MARK } from "../../lib/release";

export default function LazyPage() {
  return (
    <main>
      <p id="release">{RELEASE_MARK}</p>
      <LazyLoader />
    </main>
  );
}
