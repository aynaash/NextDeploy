"use client";

import { useRouter } from "next/navigation";
import { authClient } from "@/lib/dashboard/auth-client";
import { buttonGhost } from "@/lib/lab/ui";

export default function SignOutButton() {
  const router = useRouter();
  return (
    <button
      type="button"
      className={buttonGhost}
      onClick={async () => {
        await authClient.signOut();
        router.replace("/dashboard/sign-in");
        router.refresh();
      }}
    >
      Sign out
    </button>
  );
}
