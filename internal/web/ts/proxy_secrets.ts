// The Proxy secrets page (/proxy-secrets): register a static Vaultwarden proxy secret by its item
// id and metadata, see its policy and coverage, grant it to one V2 workflow until a short expiry
// and revoke that exact grant (lib/proxysecrets).

import { mountProxySecrets } from "./lib/proxysecrets";

const root = document.getElementById("proxy-secrets");
if (root) mountProxySecrets(root);
