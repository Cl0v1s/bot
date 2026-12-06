% Base de faits et règles du système de support de décision.
%
% Prédicats de la base (dynamiques, enrichis pendant la session) :
%   status(Id, State)          fait positif connu : Id est dans l'état State
%   not_status(Id, State)      fait négatif connu : Id N'est PAS dans l'état State
%                              (ni status ni not_status = inconnu, pas vérifié)
%   requires(Action, Cond)     prérequis de Action ; Cond = status(I,S) | not(status(I,S))
%   causes(Action, Effect)     effet de Action ; même forme que Cond
%   fact_provider(Id, Hint)    indice : comment vérifier l'état de Id (outil, commande...)

:- dynamic(status/2).
:- dynamic(not_status/2).
:- dynamic(requires/2).
:- dynamic(causes/2).
:- dynamic(fact_provider/2).

% Point d'extension « provider » : une extension (voir ext_*.pl) définit
%   provider(Id, State, V)
% qui, pour un fait qu'elle sait MESURER, réussit avec V = true | false |
% unknown, et échoue sinon. Avant d'évaluer status(Id, State), le noyau
% rafraîchit le fait : la mesure remplace l'ancien status/not_status (ou
% l'efface si V = unknown). status/2 reste ainsi l'unique source de vérité ;
% un fait mesuré écrase un fait enregistré à la main (le monde a changé).
% Sans extension, provider/3 est vide : rien n'est mesuré.
:- dynamic(provider/3).

refresh(I, S) :-
    (   provider(I, S, V)
    ->  retractall(status(I, S)),
        retractall(not_status(I, S)),
        record(I, S, V)
    ;   true
    ).

record(I, S, true)  :- !, assertz(status(I, S)).
record(I, S, false) :- !, assertz(not_status(I, S)).
record(_, _, _).

% cond_value(+Cond, -V) : V = true | false | unknown (trois valeurs, jamais
% de « faux par défaut » : un état non vérifié est unknown, pas false).
cond_value(C, V) :- cond_value_(C, V0), V = V0.

cond_value_(status(I, S), V) :- refresh(I, S), stored_value(I, S, V).
cond_value_(not(C), V) :- cond_value_(C, V0), neg_value(V0, V).

stored_value(I, S, true)  :- status(I, S), !.
stored_value(I, S, false) :- not_status(I, S), !.
stored_value(_, _, unknown).

neg_value(true, false).
neg_value(false, true).
neg_value(unknown, unknown).

% known_actions(-Actions) : toutes les actions déclarées, sans doublon.
% memberchk/2 n'existe pas dans ichiban/prolog.
memberchk(X, L) :- member(X, L), !.

known_actions(As) :- findall(A, (requires(A, _) ; causes(A, _)), L), sort(L, As).

% missing_conds(+Action, -Missing) : prérequis non satisfaits, V-Cond.
missing_conds(A, Missing) :-
    findall(V-C, (requires(A, C), cond_value(C, V), V \== true), Missing).

% can_do(+Action) : tous les prérequis sont vrais. C'est le filtre de
% sécurité : une action qui échoue ici n'est pas proposée comme possible.
can_do(A) :- ( requires(A, _) ; causes(A, _) ), missing_conds(A, []), !.

% Filtre structurel de divulgation. Une extension déclare, avec
%   reveal_gate(Entité, État)
% les faits dont la lecture DIVULGUE du contenu (ex : le listing d'un
% répertoire). may_reveal(+Entité, +État) réussit si le fait n'est pas soumis
% au filtre, ou si une action qui le cause est réalisable (can_do/1) : le LLM
% ne peut pas lire ce contenu sans qu'une action déclarée l'autorise. Le
% filtre vaut ce que valent les règles : une action sans requires passe.
:- dynamic(reveal_gate/2).

may_reveal(E, S) :- \+ reveal_gate(E, S), !.
may_reveal(E, S) :- causes(A, status(E, S)), can_do(A), !.

% Planification par chaînage arrière.
%   plan_goal(+Cond, +Visited, -Steps)
% Steps : do(Action) | verify(Cond) | blocked(Cond)
%   - condition déjà vraie : rien à faire
%   - condition inconnue    : verify(Cond) (le LLM choisit comment vérifier)
%   - condition fausse      : une action qui la cause, précédée du plan de
%                             ses propres prérequis ; sinon blocked(Cond)
plan_goal(G, _, []) :- cond_value(G, true), !.
plan_goal(G, _, [verify(G)]) :- cond_value(G, unknown), !.
plan_goal(G, Vis, _) :- memberchk(G, Vis), !, fail.
plan_goal(G, Vis, Steps) :-
    findall(Sc-St,
            ( causes(A, G),
              plan_action(A, [G|Vis], St0),
              append(St0, [do(A)], St),
              plan_score(St, Sc) ),
            Opts),
    ( Opts == [] -> Steps = [blocked(G)]
    ; keysort(Opts, Sorted), Sorted = [_-Steps|_] ).

% plan_action(+Action, +Visited, -Steps) : étapes préalables à Action.
plan_action(A, Vis, Steps) :-
    findall(C, requires(A, C), Cs),
    plan_all(Cs, Vis, Steps).

plan_all([], _, []).
plan_all([C|Cs], Vis, Steps) :-
    plan_goal(C, Vis, S1),
    plan_all(Cs, Vis, S2),
    append(S1, S2, Steps).

plan_score([], 0).
plan_score([S|T], Sc) :- plan_score(T, R), step_weight(S, W), Sc is R + W.
step_weight(blocked(_), 100).
step_weight(verify(_), 10).
step_weight(do(_), 1).

dedup(L, R) :- dedup_(L, [], R).
dedup_([], _, []).
dedup_([X|T], Seen, R) :-
    ( memberchk(X, Seen) -> dedup_(T, Seen, R)
    ; R = [X|R1], dedup_(T, [X|Seen], R1) ).

% plan_for_goal(+Cond, -Steps) / plan_for_action(+Action, -Steps) : plan sans doublon.
plan_for_goal(G, Steps) :- plan_goal(G, [], S0), dedup(S0, Steps).
plan_for_action(A, Steps) :- plan_action(A, [], S0), dedup(S0, Steps).

% Accès « à plat » pour Go : une étape par index (1-based).
%   step_row(Steps, N, Kind, Arg) avec Arg = action (do) ou condition (verify/blocked)
step_row(Steps, N, Kind, Arg) :- nth1(N, Steps, S), S =.. [Kind, Arg].

% Entités : dans status(Entité, État), l'entité est un atome simple (un nom)
% ou un NOEUD TYPÉ type(Nom). Noeud de base : file(Chemin), un chemin du
% système de fichiers. Le type dit à quelle extension l'entité s'adresse.
%   entity_parts(+Entité, -Type, -Nom) ; Type = '' pour un atome simple.
entity_parts(E, T, N) :- compound(E), E =.. [T, N], !.
entity_parts(E, '', E).

% cond_parts(+Cond, -Neg, -Type, -Nom, -State) : décomposition d'une condition.
cond_parts(not(status(E, S)), true, T, N, S) :- !, entity_parts(E, T, N).
cond_parts(status(E, S), false, T, N, S) :- entity_parts(E, T, N).
