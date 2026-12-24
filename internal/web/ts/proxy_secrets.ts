// The Proxy secrets page (/proxy-secrets): register a static Vaultwarden proxy secret by its item
// id and metadata, see its policy and coverage, grant it to one V2 workflow until a short expiry
// and revoke that exact grant (lib/proxysecrets); and do the same for a repository that asks for
// it (#repos, ?repo=github.com/<owner>/<repo>; lib/reposecrets).

import { mountProxySecrets } from "./lib/proxysecrets";
import { mountRepoSecrets } from "./lib/reposecrets";

const root = document.getElementById("proxy-secrets");
const repos = document.getElementById("repos");
if (root) {
  const section =
    repos &&
    mountRepoSecrets(repos, {
      repo: new URLSearchParams(location.search).get("repo") || "",
      broker: root.dataset.broker === "configured",
      changed: () => void page.reload(),
    });
  const page = mountProxySecrets(root, undefined, () => void section?.reload());
}
