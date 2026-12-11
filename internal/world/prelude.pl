% Journal des appels d'outils, sous forme de faits (voir package world).
%
%   call_tool(Id, Outil)        appel numéro Id de Outil
%   call_arg(Id, Nom, Valeur)   argument de l'appel (valeur normalisée)
%   success(Id, Outil, Ref)     l'appel a réussi ; Ref = empreinte du résultat
%   error(Id, Outil, Raison)    l'appel a échoué
%   stale(Id)                   résultat périmé (un appel modifiant a touché
%                               aux mêmes arguments depuis)
%   stale_by(Id, M)             Id est périmé par l'appel modifiant M (ou
%                               `manuel` : demande explicite du modèle)
%   invalidated(Id, Raison)     péremption demandée par le modèle, avec sa raison
%   dup(Id, Ancien)             Id répétait l'appel Ancien (non ré-exécuté)
%   etag(Id, Chemin, Etag)      état du chemin (argument de l'appel) à la fin
%                               de l'appel : taille/mtime/inode/empreinte
%
% Prédicats natifs (Go) : lie/2 — deux valeurs sont égales, ou deux chemins
% dont l'un contient l'autre ; etag_now/2 — état actuel d'un chemin.

:- dynamic(call_tool/2).
:- dynamic(call_arg/3).
:- dynamic(success/3).
:- dynamic(error/3).
:- dynamic(stale/1).
:- dynamic(stale_by/2).
:- dynamic(invalidated/2).
:- dynamic(dup/2).
:- dynamic(etag/3).
:- dynamic(acted/1).
:- dynamic(opaque/1).

outcome(Id) :- success(Id, _, _).
outcome(Id) :- error(Id, _, _).

% Un argument de A absent (ou différent) chez B.
diff(A, B) :- call_arg(A, N, V), \+ call_arg(B, N, V).
same_args(A, B) :- \+ diff(A, B), \+ diff(B, A).

% A et B ont au moins un argument en commun (valeur égale ou chemin
% parent/enfant, quel que soit le nom de l'argument).
commun(A, B) :- call_arg(A, _, V), call_arg(B, _, W), lie(V, W).

% Un chemin de l'appel Id a changé depuis (modification hors du harnais
% comprise) : son etag actuel diffère de celui consigné.
changed(Id) :- etag(Id, P, E), etag_now(P, Now), E \== Now.

% L'erreur Id a été suivie d'un succès du même outil avec les mêmes arguments.
resolved(Id, Later) :-
    error(Id, T, _), success(Later, T, _), Later > Id, same_args(Id, Later).
% L'erreur Id a aussi été suivie d'un appel à effet réussi sur le même chemin
% (autre outil : create_file raté, puis edit_file réussi sur ce fichier).
resolved_equiv(Id, Later) :-
    error(Id, _, _), call_arg(Id, _, V), is_path(V),
    acted(Later), Later > Id, success(Later, _, _), call_arg(Later, _, W), V == W.
unresolved(Id) :- error(Id, _, _), \+ resolved(Id, _), \+ resolved_equiv(Id, _).

% --- Preuve des affirmations de fin de tour (voir turn_status) -------------
%   acted(Id)          appel à effet (modifiant, shell, notes), quelle qu'en soit l'issue
%   opaque(Id)         appel à effet dont les fichiers touchés ne sont pas dans
%                      ses arguments (run_shell, run_claude)
%   writes(Id, P)      appel réussi d'un outil fichier sur le chemin P
%   proven(Kind, P, S) l'affirmation Kind sur P est établie par un appel
%                      postérieur à S ET par l'état actuel du disque
%   unverifiable(S)    un appel opaque réussi après S : une affirmation non
%                      prouvée peut être l'effet d'une commande (non vérifiable)
file_tool(create_file).
file_tool(edit_file).
file_tool(edit_json).
writes(Id, P) :- file_tool(T), call_tool(Id, T), success(Id, T, _), call_arg(Id, _, P).
proven(file_modified, P, S) :- writes(Id, P), Id > S, etag_now(P, E), E \== absent.
proven(file_created, P, S) :-
    call_tool(Id, create_file), success(Id, create_file, _), Id > S,
    call_arg(Id, _, P), etag_now(P, E), E \== absent.
unverifiable(S) :- opaque(Id), Id > S, success(Id, _, _).

% Mêmes arguments exécutés deux fois (le résultat du premier était périmé,
% ou l'outil n'est pas dédoublonné) : un appel refait.
reexecuted(Old, New) :-
    call_tool(New, T), call_tool(Old, T), Old < New,
    outcome(Old), outcome(New), same_args(Old, New).

% L'appel New répète l'appel Old : même outil, mêmes arguments, résultat
% encore valable (non périmé par un appel modifiant, chemins inchangés).
repeat_of(New, Old) :-
    call_tool(New, T), call_tool(Old, T), Old < New,
    outcome(Old), \+ stale(Old), same_args(New, Old), \+ changed(Old).

% Le résultat de R est périmé par l'appel modifiant M.
touched(M, R) :- commun(M, R), R < M, outcome(R), \+ stale(R).
