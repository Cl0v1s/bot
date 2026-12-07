# bot

Petit harnais LLM en Go, avec très peu de dépendances externes (SQLite pour l'ontologie, `go-msgauth` pour la vérification DKIM ; le reste est de la stdlib).

- Parle à un LLM via une API compatible OpenAI (`/v1/chat/completions`), typiquement un serveur local (llama.cpp, vLLM, Ollama en mode OpenAI, etc.).
- Mode `chat` : session interactive en console, avec streaming de la réponse.
- Mode `mail` : lit périodiquement les mails non lus d'une boîte IMAP, génère une réponse via le LLM et l'envoie automatiquement par SMTP, avec le même sujet que l'original (sans préfixe "Re:"). Le threading ("affichage conversation" de Thunderbird et consorts) repose sur les en-têtes `Message-Id`/`In-Reply-To`/`References`, générés et chaînés correctement.
- Gère l'historique de conversation et le **compacte automatiquement** (résumé via le LLM) quand le contexte estimé atteint la fraction `CONTEXT_COMPACT_AT` (95 % par défaut) de la fenêtre du modèle.
- Tool calling (function calling) : le LLM peut appeler des outils locaux (shell, lecture/écriture de fichier, requête HTTP). Les appels d'outils et leurs résultats sont affichés/journalisés à part, nettement séparés du texte de réponse.

## Configuration

Le fichier `.env` est lu depuis le **workspace** (`WORKSPACE_DIR/.env`, `~/bot-workspace/.env` par défaut) — **jamais** depuis le répertoire courant : lancer `./bot` depuis un dossier différent d'une fois sur l'autre ne doit pas faire "perdre" la configuration, comme pour le reste du workspace (skills, mémoire...). Pour changer cet emplacement, définissez `WORKSPACE_DIR` comme une vraie variable d'environnement (`export WORKSPACE_DIR=...`), pas dans le fichier `.env` lui-même — sa propre localisation ne peut pas dépendre de son propre contenu.

Au tout premier lancement, si ce fichier n'existe pas encore, il est créé automatiquement avec le contenu de `.env.example` (embarqué dans le binaire) : éditez-le ensuite à l'emplacement indiqué ci-dessus, pas à la racine du dépôt. Variables déjà présentes dans l'environnement (réel) toujours prioritaires sur celles du fichier.

### Référence des variables

Toutes les variables sont documentées, avec leurs valeurs par défaut, dans `.env.example`. Récapitulatif :

| Domaine | Variables |
|---|---|
| LLM | `LLM_BASE_URL`, `LLM_API_KEY`, `LLM_MODEL`, `SYSTEM_PROMPT`, `LLM_TIMEOUT` (10m), `LLM_MAX_TOKENS`, `LLM_MAX_RETRIES` (5), `LLM_PARALLEL` (1) |
| Contexte | `LLM_CONTEXT_TOKENS` (8192), `CONTEXT_COMPACT_AT` (0.95), `CONTEXT_KEEP_LAST` (6), `CONTEXT_MASK_AT` (0.7), `CONTEXT_KEEP_TOOL_RESULTS` (4) |
| IMAP (mode mail) | `IMAP_HOST`, `IMAP_PORT` (993), `IMAP_USER`, `IMAP_PASSWORD`, `IMAP_MAILBOX` (INBOX), `IMAP_TLS` (true, `false` refusé) |
| SMTP (mode mail) | `SMTP_HOST`, `SMTP_PORT` (587), `SMTP_USER`, `SMTP_PASSWORD`, `SMTP_FROM`, `SMTP_TLS_MODE` (`starttls` \| `tls` ; `none` refusé) |
| Mode mail | `POLL_INTERVAL` (60s), `MAIL_ALLOW_FROM`, `MAIL_REQUIRE_DKIM` (true), `MAIL_MAX_BODY_CHARS` (12000), `MAIL_TOOLS_ENABLED` (false) |
| Outils | `CHAT_TOOLS_ENABLED` (true), `TOOLS_SHELL_TIMEOUT` (30s), `TOOLS_SHELL_MAX_TIMEOUT` (10m, plafond du `timeout_seconds` demandé par le modèle), `TOOLS_SHELL_NOTIFY_THRESHOLD` (20s, notification de bureau en fin de commande plus longue ; 0 = désactivé ; mode chat), `TOOLS_HTTP_TIMEOUT` (20s), `TOOLS_BROWSER_FETCH_TIMEOUT` (45s) |
| `run_claude` | `TOOLS_CLAUDE_ENABLED` (true), `TOOLS_CLAUDE_BIN` (`claude`), `TOOLS_CLAUDE_PERMISSION_MODE` (`auto`), `TOOLS_CLAUDE_TIMEOUT` (10m), `TOOLS_CLAUDE_MAX_TIMEOUT` (30m) |
| Agent | `AGENT_MAX_STEPS` (8), `AGENT_MAX_CONSECUTIVE_SHELL_FAILURES` (5), `AGENT_REAL_USER_WINDOW` (5m) |
| Ontologie | `ONTOLOGY_ENABLED` (true), `ONTOLOGY_IDLE` (5m), `CONTEXT_COMPACT_IDLE` (10m), `ONTOLOGY_CLEAN_ON_START` (true), `ONTOLOGY_ORPHAN_DAYS` (90), `ONTOLOGY_EMBEDDING_MODEL` (vide = désactivé), `ONTOLOGY_RELATION_SIMILARITY` (0.9), `ONTOLOGY_NER_MODEL` / `ONTOLOGY_POS_MODEL` (modèles NER/POS du rappel ; vide = désactivé) |
| Sandbox | `SANDBOX_USER_ENABLED` (true), `SANDBOX_SSH_KEY` (aucune) |
| Voix | `VOICE_ENABLED` (false), `VOICE_RECORD_CMD` (vide = `pw-record` ; sinon commande écrivant du PCM s16 mono 16 kHz sur sa sortie, ex. `arecord -q -f S16_LE -r 16000 -c 1 -t raw`), `VOICE_MAX_DURATION` (60s), `VOICE_CORRECT` (true), `VOICE_SILENCE_STOP` (2s), `VOICE_SILENCE_THRESHOLD` (500), `VOICE_TTS_ENABLED` (true), `VOICE_TTS_CMD`, `STT_MODEL` (`large-v3-turbo`), `STT_LANGUAGE` (`fr`), `STT_ENGINE` (`gguf`), `STT_DEVICE` (`cpu`) |

Les détails de chaque groupe sont dans les sections correspondantes plus bas.

## Utilisation

```sh
go build -o bot .

./bot chat     # mode interactif console
./bot mail     # boucle de lecture/réponse automatique aux mails
```

En mode `chat` :
- `/exit` ou `/quit` — quitter
- `/reset` — vider l'historique de la conversation
- `/stats` — afficher le nombre de messages et l'estimation de tokens utilisés
- Une barre d'état permanente au-dessus du prompt affiche l'occupation du contexte (jauge, %, tokens), en jaune à l'approche du seuil de compaction et en rouge au-delà ; elle est rafraîchie à chaque retour au prompt.
- `/context` — afficher l'occupation du contexte (jauge) et sa répartition par catégorie : prompt système, messages, appels et résultats d'outils
- `/ontology` — taille de l'ontologie ; `/ontology explore [concept] [profondeur]` — écrit un SVG du graphe (ou du voisinage du concept, 2 sauts par défaut, 80 concepts max) dans `scratchpad/ontologie-*.svg` du workspace, à ouvrir dans un navigateur (couleur = type, taille = nombre de liens, survol = description) ; `/ontology clean` — plan de nettoyage sans rien modifier ; `/ontology clean apply` — l'applique (voir "Ontologie")
- `/compact` — forcer une compaction immédiate (résumé, voir "Gestion du contexte" plus bas), comme si le seuil `CONTEXT_COMPACT_AT` venait d'être atteint. Utile pour alléger le contexte à la demande plutôt que d'attendre.

Chaque tour (réponse du modèle, y compris ses éventuels appels d'outils) s'exécute en tâche de fond : vous pouvez continuer à taper pendant qu'il tourne. Dans un vrai terminal, la ligne en cours de saisie reste affichée en bas de l'écran, intacte : la réponse du modèle s'écrit au-dessus d'elle au fil du streaming, sans jamais la couper (une saisie plus longue que la largeur du terminal s'étend sur plusieurs lignes et reste éditable normalement). Les lignes tapées pendant ce temps sont mises en file d'attente et traitées automatiquement, dans l'ordre, dès que le tour en cours se termine (commandes `/exit`, `/new`... comprises). Plusieurs messages consécutifs en attente sont **fusionnés en un seul envoi** (séparés par une ligne vide) plutôt que d'enchaîner un tour par message ; une commande en file (`/new`, `/compact`, `/stats`, `/exit`...) interrompt la fusion et s'exécute à sa place, entre les messages qui la précèdent et ceux qui la suivent. Exception : si le modèle demande une confirmation pendant son tour (permission d'accès à un répertoire, mise en place du sandbox), c'est la ligne suivante que vous tapez qui lui répond, pas la file. Un Ctrl+C annule le tour en cours et vide la file d'attente.

Les réponses du modèle sont **streamées** en mode chat, y compris quand des outils sont proposés : le raisonnement (`reasoning_content`, affiché en gris sous `┄ réflexion`) puis le texte de réponse s'affichent au fil de la génération, et les `tool_calls` sont reconstitués à partir des fragments reçus avant d'être exécutés. Le mode mail reste en non-streamé (rien à afficher en direct).

`LLM_MAX_TOKENS` (par défaut 50 % de `LLM_CONTEXT_TOKENS`, raisonnement compris ; 0 = ne rien transmettre) borne la longueur de chaque réponse (`max_tokens`). Sans cette limite, certains serveurs (llama.cpp via Unsloth Studio, vu en pratique) autorisent une génération jusqu'à remplir toute la fenêtre de contexte : un modèle parti en boucle dans son raisonnement peut alors bloquer un tour pendant des dizaines de minutes. Une réponse coupée par cette limite (`finish_reason: "length"`) est signalée par un avertissement, et ses éventuels appels d'outils (probablement tronqués) ne sont **pas** exécutés.

`LLM_MAX_RETRIES` (5 par défaut ; 0 = désactivé) : en cas d'erreur transitoire — serveur injoignable ou redémarré, connexion réinitialisée, flux coupé en pleine réponse (`unexpected EOF`), status 502/503/504, erreur serveur passagère (« An internal error occurred », « Lost connection to the model server ») —, la requête en cours est automatiquement rejouée avec un délai croissant (1 s, 2 s, 4 s…, plafonné à 30 s), avec un avertissement à chaque reprise. La génération interrompue ne pouvant pas être poursuivie là où elle s'était arrêtée, la réponse partielle déjà affichée est abandonnée et la réponse repart de zéro. Un dépassement de `LLM_TIMEOUT` n'est pas relancé.

`LLM_PARALLEL` (1 par défaut ; 0 = ne rien transmettre) : nombre de slots parallèles demandés au serveur quand le bot recharge automatiquement le modèle (`n_parallel` de `/load`, Unsloth Studio). Le réglage de l'interface d'Unsloth n'est pas conservé d'un chargement à l'autre : sans ce paramètre, le serveur recharge avec son défaut (4 slots partageant le contexte).

`LLM_CACHE_RAM` (vide par défaut = ne rien transmettre) : mémoire en MiB que llama-server peut consacrer au cache de prompt évincé des slots (`--cache-ram`, champ `cache_ram` de `/load`). `0` désactive ce cache, `-1` lève la limite ; vide = défaut de llama.cpp (8192). Comme `LLM_PARALLEL`, n'est appliqué qu'au rechargement automatique du modèle par le bot.

L'extraction de l'ontologie plafonne sa propre génération à 8192 tokens, quelle que soit `LLM_MAX_TOKENS` (la sortie attendue est un petit JSON).

## Gestion du contexte

La taille du contexte est estimée grossièrement (~4 caractères/token). Quand elle atteint la fraction `CONTEXT_COMPACT_AT` (0.95 par défaut) de `LLM_CONTEXT_TOKENS`, les messages les plus anciens sont résumés en un seul message via un appel au LLM (avec un vrai résumé structuré — voir plus bas pourquoi le format de cet appel est particulier), en conservant tels quels les `CONTEXT_KEEP_LAST` derniers messages. Cet appel de résumé ne propose aucun outil au modèle (il ne doit produire que du texte) : une réponse vide ou invalide (ex: un appel d'outil échappé en texte) fait échouer la compaction plutôt que de remplacer l'historique par un résumé creux — elle sera retentée au tour suivant (une seule fois par tour), sans jamais bloquer la réponse.

**Masquage des anciens résultats d'outils** : dès que le contexte atteint `CONTEXT_MASK_AT` (0.7 par défaut, `0` = désactivé), le contenu des résultats d'outils les plus anciens (hors les `CONTEXT_KEEP_TOOL_RESULTS` derniers, et seulement s'ils dépassent ~400 caractères) est remplacé par un court placeholder indiquant l'outil et la taille d'origine ; le modèle relance l'outil s'il en a de nouveau besoin. Gratuit (aucun appel LLM), et appliqué avant la compaction, qu'il permet souvent d'éviter. Les appels d'outils et leur ordre sont conservés.

**Filet de sécurité de dernier recours** : si, même après (une tentative de) compaction, l'historique dépasse encore la fenêtre réelle du modèle (`LLM_CONTEXT_TOKENS`, pas seulement le seuil `CONTEXT_COMPACT_AT`), les messages les plus anciens sont supprimés sans passer par le LLM (aucun résumé, juste une coupe), jusqu'à repasser sous la limite — pour ne jamais envoyer une requête vouée à être rejetée par le serveur pour dépassement de contexte. Garde toujours au moins le dernier message, ne coupe jamais un groupe [appel d'outil + ses résultats], et le signale explicitement (`[avertissement: ...supprimé(s) sans résumé]`).

**Pourquoi l'appel de résumé a un format particulier** : rejouer la conversation à résumer avec ses vrais rôles (`user`/`assistant`/`tool`) pousse certains modèles à *continuer* la conversation (produire le tour suivant) plutôt qu'à obéir à l'instruction de résumer, faute de percevoir l'instruction système comme prioritaire sur le déroulé de la conversation — vérifié empiriquement. Le harnais sérialise donc la conversation à résumer en un unique message `user` (texte, sans les mots "Utilisateur"/"Assistant"), suivi d'une demande explicite de résumé — un schéma bien plus fiable pour obtenir un vrai résumé plutôt qu'une réponse de chat.

### Mémoire long terme : rappel automatique depuis l'ontologie

Il n'y a plus de fichier `MEMORY.md` : ni créé dans le workspace, ni injecté dans le prompt système, ni alimenté par la compaction (qui ne fait plus que le résumé). La mémoire long terme est le graphe de connaissances (voir « Ontologie » plus bas), consulté **automatiquement** avant chaque requête au LLM, en chat comme en mail :

1. les **concepts clés** du message de l'utilisateur sont identifiés par deux modèles exécutés sur CPU, en Go pur (hugot, ONNX quantifié) : **NER** (entités nommées : personnes, organisations, lieux ; `ONTOLOGY_NER_MODEL`, multilingue) et **POS** (étiquetage morpho-syntaxique : noms communs, noms propres, adjectifs ; `ONTOLOGY_POS_MODEL`, français). Ils sont complétés par des heuristiques pour ce que ces modèles reconnaissent mal (sigles, identifiants techniques comme `node.js`, passages entre guillemets) ;
2. chaque terme est recherché dans l'ontologie (nom du concept présent tel quel dans le message, de préférence le plus précis : « Synapse Medicine » avant « Synapse ») ;
3. ce que l'ontologie en sait (type, description, liens) est **ajouté à la fin du message de l'utilisateur**, dans un bloc `[MÉMOIRE — ceci n'est PAS un message de l'utilisateur] … [FIN DE LA MÉMOIRE]` qui précise au modèle que ce sont ses propres notes et non des propos de l'utilisateur (5 concepts et 2000 caractères au plus).

Le bloc fait partie du message conservé dans l'historique (le cache du serveur reste valide d'un tour à l'autre), mais il est **retiré avant l'extraction ontologique et la détection de skills** : la base ne se nourrit pas de ses propres rappels.

Les modèles (~135 Mo + ~110 Mo) sont téléchargés une fois dans `<WORKSPACE_DIR>/nlp` et chargés en tâche de fond au démarrage du REPL et du mode mail ; déchargés après 5 min d'inactivité (et par `/unload`), rechargés à la demande. Tant qu'ils ne sont pas prêts, ou s'ils sont désactivés (variable vide), les heuristiques seules les remplacent. Sans ontologie (`ONTOLOGY_ENABLED=false`) ou sans concept reconnu, le message part inchangé. Comme pour l'extraction ontologique, le contenu d'un mail est non fiable : un « fait » injecté dans le graphe par un expéditeur autorisé peut ressortir dans ce bloc.

**Migration** : un ancien `MEMORY.md` du workspace n'est plus lu ni modifié (pas supprimé : relisez-le et, si besoin, dites au modèle ce qu'il doit retenir pour qu'il soit extrait dans l'ontologie).

## Mode mail — sécurité

- `MAIL_ALLOW_FROM` : liste blanche d'expéditeurs (adresses séparées par des virgules) autorisés à déclencher une réponse automatique. **Obligatoire** : vide, le mode mail refuse de démarrer. Un mail d'un expéditeur non listé est marqué comme lu mais jamais répondu. Sont aussi ignorés (marqués lus, sans réponse) : mails à plusieurs en-têtes `From`, sans `Message-ID` ou sans `Date` récente (moins de 7 jours), mails automatiques (`Auto-Submitted`, `Precedence: bulk/list`, `List-Id`, `noreply`/`mailer-daemon`) et `Message-ID` déjà traités. Avec `MAIL_REQUIRE_DKIM`, l'en-tête `Date` doit en plus être couvert par la signature.
- `MAIL_REQUIRE_DKIM` (défaut `true`) : vérifie la signature DKIM de chaque mail entrant ; sans signature valide et alignée sur le domaine du `From`, le mail est marqué lu et ignoré (protège `MAIL_ALLOW_FROM` du spoofing du `From`). Nécessite que le serveur IMAP conserve les en-têtes `DKIM-Signature` d'origine ; la clé publique est récupérée par DNS.
- `MAIL_MAX_BODY_CHARS` : troncature du corps du mail transmis au LLM (protection contre les mails abusivement longs).

## Tool calling

Le LLM peut appeler des outils locaux si le serveur le supporte (`tools`/`tool_calls` de l'API OpenAI). Outils disponibles :

- `run_shell` — exécute une commande via `sh -c`. Disponible en mode chat, et en mode mail si `MAIL_TOOLS_ENABLED=true`. **Attention en mode mail** : le corps d'un mail entrant est un contenu non fiable (voir `MAIL_ALLOW_FROM` ci-dessous, lui-même vulnérable au spoofing de l'en-tête `From:`) — l'exposer ici est un vecteur d'injection de prompt → exécution de code arbitraire, accepté en connaissance de cause. Pas de repli silencieux : si `SANDBOX_USER_ENABLED=true`, `run_shell` n'est proposé en mode mail que si le sandbox a déjà été configuré ailleurs (mode mail n'a pas de console pour le mettre en place lui-même, voir ci-dessous), sinon il est simplement absent des outils disponibles ce cycle. En mode sandboxé, une commande précise peut demander à s'exécuter sous l'identité réelle plutôt que sous le compte sandbox via `as_real_user: true` (ex: un outil dont l'authentification est liée à la session réelle, comme `glab`) — soumis à confirmation interactive, en deux modes : par défaut (`as_real_user_window` omis ou faux) la confirmation est "oneshot", valable seulement pour cette commande précise (le prochain appel `as_real_user` redemande) ; si `as_real_user_window: true` est passé sur le premier appel, une fois confirmé, une fenêtre de `AGENT_REAL_USER_WINDOW` (défaut 5 min) s'ouvre pendant laquelle les appels `as_real_user` suivants ne redemandent pas — réservé au cas où plusieurs commandes sous l'identité réelle sont prévues à la suite (typiquement précisé par une skill). Enfin, `white_list: true` (avec `as_real_user`) demande d'autoriser **cette commande exacte** (chaîne complète, arguments compris) une fois pour toutes : une fois confirmée, elle est enregistrée dans `.bot_whitelisted_commands.json` (dans le workspace) et ne redemande plus jamais, y compris aux lancements suivants ; la moindre variation redemande. Chaque entrée est aussi liée à l'empreinte SHA-256 des fichiers que la commande exécute (script appelé, scripts qu'il appelle ou source à profondeur limitée, commande résolue via le PATH, config et hooks du dépôt pour `git`) : si l'un d'eux change (le compte sandbox peut écrire dans les scripts d'une skill), la commande n'est plus reconnue et redemande (en mode mail : refusée). Les anciennes entrées sans empreinte ne valent plus que pour une commande sans fichier local référencé. Limite : un chemin construit dynamiquement par un script n'est pas vu. Pour révoquer, retirer l'entrée du fichier. Le mode mail relit ce fichier à chaque cycle et y exécute sous l'identité réelle, sans confirmation, les seules commandes qui y figurent (listées au modèle dans la description du tool) — il ne peut jamais en ajouter. `as_real_user_window`/`white_list` sont donc **indisponibles en mode mail** (aucun humain pour confirmer), et `as_real_user` y est limité aux commandes en liste blanche : le tool le signale explicitement (description ET erreur au moment de l'appel) plutôt que d'échouer avec un message générique.
- `read_file` — lecture de fichiers locaux, soumis au système de permissions par répertoire ci-dessous. `read_file` accepte `offset`/`length` **en numéros de ligne** (1 = première ligne, défaut 200 lignes/40000 octets par appel) pour lire un gros fichier par portions plutôt que de saturer le contexte : chaque appel tronqué indique en fin de résultat l'offset (de ligne) auquel reprendre. Accepte aussi `search` (expression régulière RE2/Go) en alternative à `offset`/`length` : ne renvoie que les lignes correspondantes avec quelques lignes de contexte autour (`context`, défaut 2), pour chercher quelque chose de précis sans lire tout le fichier. Refuse explicitement un fichier binaire (PDF, image, exécutable, archive...) plutôt que d'en renvoyer les octets bruts comme "texte" — détecté par la présence d'un octet NUL dans les premiers octets (heuristique standard, celle de `git`/`grep -I`).
- `create_file` — crée un nouveau fichier texte (refuse d'écraser un fichier existant ; crée les répertoires parents). Mêmes permissions/sandbox que `edit_file`. Aussi exposé en mode mail (mêmes contrôles).
- `edit_file` — modifie un fichier existant en remplaçant un passage exact (`old_string` → `new_string`, unique dans le fichier sauf `replace_all`), sans relire ni renvoyer le fichier entier : économe en contexte. Accepte `append: true` pour ajouter du texte en fin de fichier sans le relire (`old_string` ignoré) ; ne crée pas de fichier (voir `create_file`). Soumis aux permissions par répertoire/sandbox.
- `browser_fetch` — charge une URL dans un vrai navigateur **headless** (JavaScript exécuté) et retourne le DOM rendu, converti en texte lisible. Sert à récupérer une page web (y compris 403/protection anti-bot ou page qui ne se construit qu'après exécution de JavaScript côté client). Firefox est utilisé en priorité s'il est disponible sur le `PATH` (`firefox`/`firefox-esr`), piloté via `geckodriver` (protocole WebDriver classique en HTTP, binaire explicitement précisé à `geckodriver` plutôt que de le laisser deviner — pas de dépendance externe au-delà de la bibliothèque standard) ; à défaut, un navigateur basé sur Chromium trouvé sur le `PATH` (`chromium`, `chromium-browser`, `google-chrome`, `microsoft-edge`...), piloté via son mode headless intégré (`--dump-dom`) ; à défaut encore, un Chromium téléchargé par [Playwright](https://playwright.dev/) (`npx playwright install chromium`, sous `~/.cache/ms-playwright/`), utile quand rien n'est installé nativement. Échoue explicitement si rien de tout ça n'est disponible — rien n'est empaqueté avec le bot. **Flatpak explicitement non géré** : un Firefox/Chromium installé en Flatpak n'est jamais détecté (recherche sur le `PATH`, puis Playwright). Testé empiriquement : inutile pour Firefox de toute façon (son sandbox bloque `geckodriver`, qui a besoin de partager un profil temporaire par `/tmp` entre deux processus de part et d'autre de la frontière du sandbox) ; un Chromium/Brave Flatpak, lui, fonctionne à la main mais s'est révélé peu fiable spécifiquement invoqué depuis le process du bot (`bwrap: Can't find source path .../doc/by-app/...: Permission denied`, jamais reproduit à la main) — vraisemblablement un souci de portail de documents D-Bus lié au contexte d'exécution du process appelant, hors de contrôle du bot ; d'où le repli Playwright, qui contourne Flatpak entièrement. L'hôte de l'URL est résolu et refusé s'il pointe vers une adresse interne (les redirections/DNS rebinding côté navigateur ne sont pas couverts) ; le sandbox de Chrome reste actif (pas de `--no-sandbox`) : lancer le bot sous le compte non-root `llm` ou dans un conteneur autorisant les user namespaces ; ne s'exécute jamais sous le compte sandbox (l'URL est un simple argument de commande, jamais interprétée par un shell, donc sans le risque propre à `run_shell`).

**Vérifications anti-bot (Cloudflare et consorts)** : la page rendue est laissée jusqu'à 8s pour finir de se construire (`--virtual-time-budget` sur Chrome, une vraie pause sur Firefox/WebDriver) avant d'être capturée — utile pour un contenu chargé en différé ou une redirection JS. Si le résultat ressemble quand même à un écran de vérification ("Vérification de sécurité en cours", "Checking your browser"...), l'appel échoue explicitement plutôt que de renvoyer ce texte comme s'il s'agissait du contenu réel de la page.
- `request_directory_access` — seul moyen pour le modèle d'obtenir l'accès à un répertoire pour `read_file`/`edit_file`/`run_shell`/`run_claude`.
- `list_dir` — liste les noms d'entrées d'un répertoire (jamais leur contenu). **Volontairement hors du système de permissions** : accessible pour tout répertoire lisible par le processus, y compris en mode mail, pour explorer une arborescence avant de demander l'accès à un répertoire précis.
- `math` — évalue une expression mathématique (`+ - * / % ^`, parenthèses, fonctions `sqrt`/`ln`/`log`/`sin`/`round`/`min`/`max`..., constantes `pi`/`e`/`tau`) en flottants 64 bits. Calcul pur, sans effet de bord : hors du système de permissions, disponible aussi en mode mail. Division par zéro et résultats hors domaine sont des erreurs explicites.
- `run_claude` — délègue une tâche à Claude Code (`claude -p`, `TOOLS_CLAUDE_*`) dans un répertoire autorisé. Tourne **toujours sous l'identité réelle, hors sandbox** (Claude Code a besoin des identifiants du vrai `HOME`), avec `--permission-mode` = `TOOLS_CLAUDE_PERMISSION_MODE` (défaut `auto`). Mode chat : confirmation interactive à chaque appel. Mode mail : proposé **uniquement si `SANDBOX_USER_ENABLED=false`** (où `run_shell` tourne déjà sous l'identité réelle), et alors **sans confirmation** — même avertissement d'injection de prompt que `run_shell`.
- `save_to` (paramètre de `browser_fetch`, mode chat uniquement) — enregistre le contenu complet dans un fichier, avec exactement les mêmes contrôles que `edit_file`.

Activation : `CHAT_TOOLS_ENABLED` (défaut `true`) et `MAIL_TOOLS_ENABLED` (défaut `false` ; une fois activé, expose `read_file`/`browser_fetch`/`request_directory_access`/`run_shell`/`create_file`/`edit_file`). Autres réglages : `TOOLS_SHELL_TIMEOUT` (30s), `TOOLS_HTTP_TIMEOUT` (20s), `TOOLS_BROWSER_FETCH_TIMEOUT` (45s), `AGENT_MAX_STEPS` (8, nombre max d'allers-retours outils par tour avant abandon), `AGENT_MAX_CONSECUTIVE_SHELL_FAILURES` (5, nombre d'échecs `run_shell` d'affilée — code de sortie non nul, timeout, ou erreur du tool — au-delà duquel un message est injecté dans la conversation pour pousser le modèle à changer d'approche plutôt qu'à retenter indéfiniment la même commande ; remis à zéro dès qu'un `run_shell` réussit ; `<= 0` désactive), `AGENT_REAL_USER_WINDOW` (5m, durée de la fenêtre ouverte par `as_real_user_window: true` sur `run_shell`, voir ci-dessus).

### Permissions sur les répertoires

**Fichiers protégés, quel que soit le mode** : `.env`, `.bot_allowed_dirs.json`, `.bot_whitelisted_commands.json`, ainsi que tout chemin passant par `.ssh`, `.gnupg`, `.netrc` ou `.git-credentials`, ne sont jamais lisibles ni modifiables par `read_file`/`edit_file`/`save_to` (même dans le workspace, pourtant toujours accessible), jamais accordés au compte sandbox par un octroi de répertoire, et les fichiers d'état ne sont chargés que s'ils appartiennent à l'utilisateur courant, ne sont pas un lien symbolique, et ne sont accessibles ni au groupe ni aux autres — un fichier trop ouvert (cas d'un workspace accordé avant cette protection) est remis en `0600` avec un avertissement dans le journal, un fichier appartenant à quelqu'un d'autre (typiquement recréé par le compte sandbox, qui a le droit d'écriture sur le workspace) est refusé. Sans ça, une commande sandboxée pourrait ajouter une commande à la liste blanche `as_real_user` (exécutée ensuite sous l'identité réelle sans confirmation en mode mail), ou désactiver le sandbox dans `.env` pour le lancement suivant.

**Octrois trop larges refusés d'office** (sans même poser la question) : la racine, les répertoires système usuels (`/etc`, `/usr`, `/var`, `/home`...), votre répertoire personnel et ses parents. En mode sandbox, un octroi rend tout le contenu du répertoire accessible au compte `llm` : demandez un sous-répertoire précis. En particulier, `run_shell` demande l'accès au répertoire depuis lequel `./bot` a été lancé — lancez-le depuis le dossier du projet concerné, pas depuis `$HOME`.

Par défaut, **aucun répertoire n'est accessible** à `read_file`/`edit_file`, à l'exception du workspace (voir plus bas) — ce verrou est appliqué dans le code (`internal/tools.DirPermissions`), pas seulement suggéré dans le prompt système : un chemin hors des répertoires autorisés est rejeté avant toute lecture/écriture disque, quoi que le modèle tente.

- Le modèle doit appeler `request_directory_access` pour demander l'accès à un répertoire.
- **Mode chat** : la demande déclenche une vraie question interactive dans la console (`autoriser ? [o/N]`) — c'est l'utilisateur, pas le modèle, qui décide.
- **Mode mail** : personne n'est disponible pour répondre en direct, donc toute demande y est automatiquement refusée.

**Si `SANDBOX_USER_ENABLED=true` (voir plus bas)**, la vérité vient du système : un répertoire est considéré autorisé si le compte sandbox `llm` y a *réellement* accès au niveau OS à l'instant du contrôle (`sudo -n -u llm test -r`/`-w`), pas simplement parce qu'un fichier prétend qu'il l'est. Accorder un répertoire (`request_directory_access`) le rend group-accessible à `llm` (voir `GrantDirectory` ci-dessous) : c'est cet état OS, et lui seul, qui fait foi ensuite pour `read_file`/`edit_file` — y compris entre deux lancements du programme, sans dépendre d'un fichier de persistance. Un répertoire dont le groupe/les droits auraient été changés manuellement entre-temps redevient donc inaccessible sans qu'aucun fichier n'ait besoin d'être mis à jour. `read_file`/`edit_file` s'exécutant sous l'identité réelle, le contrôle porte aussi sur **le fichier lui-même** quand il existe (pas seulement son répertoire) : un fichier que `llm` ne peut pas lire (ex: `0600` dans `/tmp`) n'est pas lisible via `read_file` non plus. La resynchronisation des droits après une écriture (`edit_file`, `save_to`) ne porte que sur le répertoire du fichier et ceux créés pour lui, jamais sur un ancêtre existant (écrire dans `/tmp/nouveau/` ne touche pas au reste de `/tmp`).

**Si le sandbox est désactivé ou indisponible**, aucune identité séparée à interroger : le programme retombe sur une liste de répertoires explicitement accordés, **partagée** entre les invocations via un fichier de persistance (JSON, chemin fixe `.bot_allowed_dirs.json`, non configurable). Un accès accordé en mode chat y est ajouté et reste valable pour le reste de la session (et couvre les sous-répertoires) ; le mode mail relit ce même fichier avant chaque cycle de poll pour bénéficier des mêmes autorisations, mais **ne peut jamais lui-même en ajouter**.

### Sandbox utilisateur système pour `run_shell`

`SANDBOX_USER_ENABLED=true` fait exécuter `run_shell` sous un compte système dédié et restreint, `llm`, plutôt que sous l'utilisateur qui a lancé le programme — défense en profondeur en plus du filtre anti-commandes destructrices, pour le cas où celui-ci serait contourné.

À chaque lancement du mode chat, le programme vérifie si l'utilisateur courant peut déjà exécuter des commandes en tant que `llm` (`sudo -n -u llm true`). Si ce n'est pas le cas, il explique précisément ce qu'il va faire et demande confirmation avant d'exécuter (via `sudo`, qui demandera le mot de passe) :

1. Créer le groupe puis l'utilisateur système `llm` (compte système, sans mot de passe, sans connexion interactive) — via `dscl` sur macOS, `useradd`/`groupadd` sur Linux.
2. Ajouter l'utilisateur courant au groupe `llm`.
3. Installer une règle sudo limitée à l'utilisateur courant, autorisant uniquement `sudo -u llm` sans mot de passe (validée avec `visudo -c` avant toute installation).

**Le mode mail ne peut jamais effectuer cette configuration lui-même** (pas de console pour demander le mot de passe `sudo`) : il se contente de vérifier si le sandbox est déjà prêt (`sudo -n -u llm true`, sans jamais déclencher de prompt). S'il ne l'est pas, `run_shell` n'est simplement pas proposé en mode mail ce cycle — configurez-le au moins une fois via le mode chat pour qu'il devienne disponible aussi en mode mail.

**Aucun `chown` n'est jamais effectué.** Quand un répertoire est accordé au modèle (`request_directory_access`) alors que le sandbox est actif, seul son **groupe** Unix est changé vers `llm` (`chgrp`, récursif, plus bit setgid sur le répertoire racine accordé) — le propriétaire ne change jamais. Si ce changement de groupe échoue, l'accès est refusé plutôt que d'accorder silencieusement un accès non isolé.

Si le sandbox est demandé (`SANDBOX_USER_ENABLED=true`) mais que sa configuration échoue ou est refusée (mode chat), ou n'est pas encore prête (mode mail), `run_shell` n'est pas proposé du tout cette session — jamais de repli silencieux vers une exécution non isolée.

Nécessite macOS ou Linux (pas testé sur d'autres plateformes).

#### Git / SSH sous le sandbox

Le compte `llm` n'a pas de répertoire personnel : sans configuration, `git` y échoue ("dubious ownership", "Please tell me who you are") et toute commande git sur un dépôt distant en SSH bloque en attendant une confirmation de clé d'hôte impossible à donner. Au premier octroi du workspace au sandbox, le programme crée automatiquement `<workspace>/.sandbox-gitconfig` (identité recopiée depuis votre config git `--global`, `safe.directory=*`, `known_hosts` dédié en `StrictHostKeyChecking=accept-new`) et le pointe via `GIT_CONFIG_GLOBAL`.

Le bot utilise **sa propre identité SSH**, jamais vos clés personnelles ni votre agent SSH : au premier octroi, une paire ed25519 sans passphrase est générée dans `<workspace>/.sandbox-ssh/id_ed25519` (lisible par `llm` via ACL, jamais de `chown`). Enregistrez `<workspace>/.sandbox-ssh/id_ed25519.pub` comme *deploy key* (accès en écriture si besoin de push) sur le dépôt distant. `core.sshCommand` force `-F /dev/null -i <clé> -o IdentitiesOnly=yes -o IdentityAgent=none`. `SANDBOX_SSH_KEY` permet de pointer explicitement vers une autre clé (à vos risques : le LLM s'authentifie alors avec cette identité) ; il n'y a plus de repli automatique sur `~/.ssh`.

Ce fichier n'est jamais réécrit une fois créé (y compris s'il a été édité à la main) : pour appliquer `SANDBOX_SSH_KEY` sur un workspace déjà initialisé sans cette option, supprimez `<workspace>/.sandbox-gitconfig` pour le faire régénérer.

## Serveurs MCP

Des serveurs [MCP](https://modelcontextprotocol.io) se déclarent dans `WORKSPACE_DIR/.bot_mcp.json` (même format que `mcpServers` de Claude Desktop/Code). Leurs outils sont proposés au modèle sous le nom `mcp_<serveur>_<outil>`, en modes chat et mail (ce dernier seulement si `MAIL_TOOLS_ENABLED`).

```json
{
  "mcpServers": {
    "fichiers": {"command": "npx", "args": ["-y", "@modelcontextprotocol/server-filesystem", "/home/moi/docs"]},
    "distant":  {"url": "https://exemple.org/mcp", "headers": {"Authorization": "Bearer ..."}, "timeout": "2m"}
  }
}
```

- Transports : `command`/`args`/`env`/`cwd` (stdio) ou `url`/`headers` (Streamable HTTP). `disabled: true` ignore un serveur. Seuls les outils sont supportés (pas de ressources, prompts ni sampling).
- Chargé une seule fois au démarrage ; un serveur en échec est signalé par un avertissement et ignoré (connexion abandonnée après 30 s).
- Fichier **protégé** comme `.env` : doit appartenir à l'utilisateur réel, pas de lien symbolique, inaccessible aux outils fichiers du modèle et au compte sandbox — les commandes déclarées s'exécutent sous votre identité, sans confirmation à chaque appel.
- La skill par défaut `configure-mcp` guide le modèle, qui écrit le fichier via `run_shell` en `as_real_user` (vous confirmez la commande).
- **OAuth 2.1 (code + PKCE)** pour les serveurs `url` : `"oauth": {}` (découverte + enregistrement dynamique) ou client pré-enregistré `"oauth": {"clientId": "...", "clientSecret": "...", "scopes": ["..."], "callbackPort": 3118}` (URL de redirection `http://localhost:<port>/callback` à déclarer chez le fournisseur ; `authorizationUrl`+`tokenUrl` si la découverte échoue). Au premier `./bot chat`, une URL s'affiche et le navigateur s'ouvre ; les jetons sont stockés et rafraîchis dans `.bot_mcp_tokens.json` (protégé, 0600). Le mode mail n'utilise que des jetons déjà obtenus.
- Au démarrage du chat, l'état de chaque serveur est affiché ; en mode mail, il est écrit dans les logs.

## Ontologie (graphe de connaissances)

Le bot maintient un graphe de **concepts** (personnes, projets, outils, méthodes, préférences...) et de **liens** entre eux (« appartient à », « utilise », « est une sous-catégorie de »...), stocké dans `ontology.db` à la racine du workspace via [go-sqlite-graph](https://github.com/justintout/go-sqlite-graph) (SQLite pur Go, sans CGO).

- **Alimentation (mode chat)** : `ONTOLOGY_IDLE` (défaut `5m`) après le dernier message de l'utilisateur (ou la fin de la dernière réponse du modèle), un appel LLM en tâche de fond analyse les messages apparus depuis la dernière extraction et fusionne concepts et liens dans la base (concepts retrouvés par nom sans tenir compte de la casse, liens dédupliqués). Le modèle reçoit la liste des concepts déjà connus pour réutiliser leurs noms. L'extraction est annulée dès que l'utilisateur écrit à nouveau, pour ne pas ralentir sa requête, et reprise après la pause suivante ; de même, un `/ontology` (clean, apply…) en cours est abandonné, sans relance, dès qu'un nouveau message arrive. Après `CONTEXT_COMPACT_IDLE` (défaut `10m`) d'inactivité, le contexte est compacté automatiquement (comme `/compact`, une fois par période d'inactivité ; `0` désactive). Seul le texte utilisateur/assistant est analysé (ni appels d'outils, ni leurs résultats). Un message `[ontologie: +N concept(s)...]` s'affiche à la fin. `ONTOLOGY_IDLE=0` désactive l'extraction automatique.
- **Interrogation** : le tool `query_ontology` (chat et mail, lecture seule, sans permission) donne la description d'un concept et ses liens, avec ses voisins jusqu'à 3 sauts (`depth`), filtrables par type de relation ; sans `query`, un aperçu (types de relations, concepts les plus connectés). Un rappel dans le system prompt demande au modèle de le consulter pendant sa réflexion avant de répondre sur le contexte de l'utilisateur.
- **Notes (remplaçables)** : en plus des liens, un concept peut porter des **notes** — préférence, contrainte, correction, précision durable que le modèle consigne avec le tool `add_note` (chat uniquement, sans permission) quand l'utilisateur lui demande de retenir quelque chose ou le corrige. Une note n'est jamais modifiée : pour la mettre à jour, le modèle ajoute la nouvelle en citant l'id de l'ancienne dans `supersedes` (`"*"` = toutes les notes actives du concept). L'ancienne est **conservée dans l'historique** (marquée « remplacée par nX », `Store.NoteHistory`) mais n'est plus présentée : seules les notes actives apparaissent dans `query_ontology` et dans le bloc de mémoire du rappel automatique (`note n2 : …`, 3 au plus par concept, les plus récentes). Elles sont stockées dans les propriétés du concept : elles suivent ses fusions (`/ontology clean`), et un concept qui en porte n'est jamais purgé comme orphelin. 500 caractères par note, 40 notes par concept (les plus anciennes notes remplacées sont élaguées d'abord). `add_note` est proposé en chat **et en mail** (si `MAIL_TOOLS_ENABLED`) : en mail, le contenu d'un mail étant non fiable, un expéditeur autorisé (`MAIL_ALLOW_FROM`) peut pousser le modèle à consigner une note persistante, qui sera aussi rappelée en mode chat (base partagée) — comme pour les « faits » de l'extraction ; relisez-les (`Store.NoteHistory`) si vous avez un doute.
  **Extraction automatique** : l'extraction en arrière-plan (chat après `ONTOLOGY_IDLE`, mail en fin de cycle) propose aussi des notes, en plus des concepts et des liens. Le modèle d'extraction voit les notes actives déjà enregistrées (30 concepts les plus récents, 6 notes chacun) et les remplace (`supersedes`) quand l'extrait les contredit ou les met à jour ; il ne retient que ce que l'**utilisateur** dit (préférences, contraintes, corrections), pas le contenu de la tâche, et le cas normal est « aucune note ». Une proposition invalide (id de note inventé, texte vide, doublon exact d'une note active) est ignorée sans perdre le reste de l'extraction ; 10 notes au plus par passage. Le résumé affiché après l'extraction indique `+N note(s)` (dont les remplacées).
- **Nettoyage** : pour que le graphe ne dérive pas, `ontology.db` est nettoyé au démarrage (chat et mail, `ONTOLOGY_CLEAN_ON_START=false` pour l'éviter) puis à la demande avec `/ontology clean` (plan, sans rien modifier) et `/ontology clean apply`. Opérations sûres, sans LLM : fusion des concepts qui ne diffèrent que par la casse, les accents, le pluriel, un article ou la ponctuation (liens réattribués, mentions additionnées, description la plus riche gardée, ancien nom conservé en alias pour que les extractions suivantes retombent sur le bon concept) ; relations ramenées à une forme canonique (« se sert de » → `UTILISE`) ; si `ONTOLOGY_EMBEDDING_MODEL` est défini, types de relation de même sens fusionnés par embeddings calculés sur CPU, en Go pur (hugot, sans Node ni cgo), par un modèle ONNX quantifié téléchargé depuis Hugging Face au premier usage dans `<WORKSPACE_DIR>/embeddings` (modèle conseillé `Xenova/paraphrase-multilingual-MiniLM-L12-v2`, ~130 Mo, vecteurs mis en cache sur disque) (similarité cosinus ≥ `ONTOLOGY_RELATION_SIMILARITY`, regroupés sous le type le plus utilisé ; jamais de fusion entre sens inverse « _PAR »/« _BY » ni négation ; téléchargement du modèle impossible : étape sautée) ; liens en double ou bouclés retirés ; réparation des concepts qui avaient perdu leur label (ancien bug qui créait des doublons dès la 3e mention) ; suppression des concepts sans aucun lien, cités une seule fois et pas revus depuis `ONTOLOGY_ORPHAN_DAYS` jours (0 = jamais). Avant toute modification, la base est copiée dans `ontology.db.bak-<date>` (les 3 dernières sont gardées). `/ontology clean` signale aussi les « doublons possibles » (« Synapse » / « Projet Synapse », fautes de frappe) ; seul `/ontology clean apply` les fait arbitrer par le modèle (une même paire peut être redemandée aux passages suivants si elle reste jugée distincte) et fusionne ceux qu'il confirme.
- `ONTOLOGY_ENABLED=false` désactive tout (base, tool, extraction). **Mode mail** : pas d'inactivité à attendre ; à la fin de chaque cycle de poll (une fois tous les mails traités, pour ne pas retarder les réponses), les nouveaux échanges des fils qui ont reçu une réponse sont analysés et fusionnés dans la même base, et `query_ontology` y est proposé si `MAIL_TOOLS_ENABLED`. Comme pour le rappel automatique, le contenu d'un mail est non fiable : un expéditeur autorisé (`MAIL_ALLOW_FROM`) peut y injecter de faux « faits », qui influenceront aussi le mode chat (base partagée). `ONTOLOGY_IDLE=0` désactive aussi cette alimentation.

## Workspace et skills

Au démarrage, le bot crée (si besoin) un répertoire **workspace**, `WORKSPACE_DIR` (défaut `~/bot-workspace`), et son sous-répertoire `skills/`. Ce dernier contient toujours d'office une skill `creer-une-skill` (recréée si absente, jamais si elle existe déjà) qui explique au modèle lui-même le format ci-dessous, pour qu'il puisse déclarer de nouvelles skills sans documentation externe.

Ce workspace est **toujours accessible** en lecture/écriture à `read_file`/`edit_file`, en mode chat comme en mode mail, sans passer par `request_directory_access` — contrairement aux autres répertoires (voir "Permissions sur les répertoires" ci-dessus), cet accès ne dépend pas du fichier partagé de répertoires autorisés et n'est jamais retiré par un rafraîchissement de celui-ci. Même chose pour `/tmp` (et `os.TempDir()`), pour les fichiers éphémères. Exception : les fichiers protégés (`.env` et fichiers d'état, voir plus haut).

Conséquence assumée : en mode sandbox, le workspace étant accordé au compte `llm`, `skills/` est modifiable par une commande `run_shell` — et son contenu est injecté dans le prompt système au lancement suivant. Une injection de prompt réussie (ex: via un mail) peut donc y persister ; relisez-le si vous avez un doute.

### Déclarer une skill

Une skill est TOUJOURS un sous-répertoire dédié de `WORKSPACE_DIR/skills/` contenant un fichier `SKILL.md` (avec un en-tête optionnel), jamais un fichier Markdown directement dans `skills/` — le sous-répertoire permet de regrouper la skill avec d'éventuels fichiers annexes dès le départ :

```
skills/ma-skill/SKILL.md
```

```markdown
---
name: ma-skill
description: ce que fait la skill et quand l'utiliser
---
Instructions détaillées pour le modèle, exemples, étapes à suivre...
```

Au démarrage, seuls le nom et la description de chaque skill trouvée sont ajoutés au prompt système (avec le chemin du fichier) : le corps complet n'est lu par le modèle que s'il appelle `read_file` sur ce chemin, pour ne pas saturer le contexte avec des skills non pertinentes à la conversation en cours.

## Commande vocale (mode chat)

Parler au bot sans avoir le focus sur le terminal, tout en local. Avec `VOICE_ENABLED=true`, `bot chat` écoute sur un socket unix (`$XDG_RUNTIME_DIR/bot-voice.sock`) les commandes envoyées par `bot voice [toggle|start|stop|cancel|status]`.

Déroulé :
1. Un appui sur le raccourci démarre l'enregistrement du micro (`pw-record`).
2. L'enregistrement s'arrête au second appui, ou tout seul après `VOICE_SILENCE_STOP` de silence.
3. L'audio est transcrit en local par Unsloth Studio, le même serveur que le LLM (voir « Serveur STT » ci-dessous).
3. bis. Avec `VOICE_CORRECT=true` (défaut), le LLM corrige ensuite la transcription à partir du contexte récent de la conversation (le modèle STT n'en a aucun : noms propres, termes techniques, homophones). Le texte brut est rappelé quand il a été modifié ; en cas d'erreur, de délai dépassé (30 s, par exemple si le serveur est occupé par un tour en cours) ou de réponse suspecte, la transcription brute est utilisée telle quelle. Les confirmations (« oui ») ne sont jamais corrigées.
4. Le texte est traité **exactement comme une ligne tapée** : message de chat (mis en file si un tour est en cours), commande `/…`, ou réponse à une confirmation en attente. On peut donc répondre « oui » ou « non » à voix haute ; la question s'affiche aussi en notification.

L'état (écoute, transcription, texte envoyé, erreurs) s'affiche en notifications de bureau (`notify-send`). Les réponses du modèle restent écrites dans le terminal (pas de synthèse vocale).

**Serveur STT.** La transcription passe par le même serveur que le LLM (`LLM_BASE_URL`, `LLM_API_KEY`), Unsloth Studio, via sa route `/api/inference/audio/transcribe/raw` : contrairement à sa route OpenAI, elle impose à chaque requête le moteur et le périphérique. Par défaut, Whisper `large-v3-turbo` sous whisper.cpp (`STT_ENGINE=gguf`) sur le CPU (`STT_DEVICE=cpu`), pour laisser tout le GPU au LLM : ~2 Go de RAM, aucune VRAM. Le modèle est à télécharger une fois dans Unsloth Studio, Paramètres → Voix (il n'est pas dans le Model Hub). Sur un CPU modeste, `STT_MODEL=small` est environ trois fois plus rapide mais moins précis. Qwen3-ASR (`STT_ENGINE=mtmd`) est rapide, mais Unsloth le lance sans limite de contexte : il réserve environ 8 Go de RAM (ou de VRAM).

**Raccourci global (GNOME).** Paramètres → Clavier → Raccourcis clavier → Raccourcis personnalisés : commande `/chemin/vers/bot voice toggle`, touche au choix (ex. Super+Espace). Le processus lancé par le raccourci doit trouver le même `$XDG_RUNTIME_DIR` que `bot chat`, ce qui est le cas dans une même session de bureau.

Si l'écoute ne s'arrête jamais seule, ou si le bot répond « rien entendu », ajuster `VOICE_SILENCE_THRESHOLD` (niveau RMS du silence).

**Réponse à voix haute.** Quand le message vient de la commande vocale (pas quand il est tapé), la réponse finale est lue par `VOICE_TTS_CMD` (défaut : `espeak-ng -v fr+robosoft8 -p 30 -s 130`, le texte lui est envoyé sur l'entrée standard). Le raisonnement, les appels d'outils et leurs résultats ne sont jamais lus ; les blocs de code, URL et marqueurs Markdown sont retirés, et la lecture est limitée à ~1500 caractères (la réponse reste entière dans le terminal). Pour changer de voix, modifier `VOICE_TTS_CMD` (`espeak-ng --voices=fr` ; variantes `robosoft`…`robosoft8`, `klatt`…`klatt6`, `UniversalRobot`). `VOICE_TTS_ENABLED=false` désactive la fonction. `bot voice stop` (ou `cancel`) coupe la lecture en cours, et démarrer une écoute aussi, pour que le micro n'enregistre pas la voix du bot.

## Limites connues

- Le client IMAP est minimal (LOGIN/SELECT/SEARCH UNSEEN/FETCH/STORE) : pas d'IDLE, pas d'OAuth2, pas de gestion avancée des dossiers.
- L'estimation du nombre de tokens est approximative (pas de tokenizer réel).
- En mode mail, les réponses sont envoyées automatiquement sans validation humaine.
- Le filtre anti-commandes destructrices (`rm -rf`, formatage, etc.) est heuristique (analyse du texte de la commande) : contournable par un attaquant motivé. La vraie protection reste de ne jamais exposer `run_shell` à un contexte non supervisé, et éventuellement d'activer `SANDBOX_USER_ENABLED`.
