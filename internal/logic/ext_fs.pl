% Extension « fichiers » : providers de faits en lecture seule, exécutés par
% Prolog. Elle s'appuie sur le point d'extension du noyau (rules.pl) :
% provider/3, dont les résultats sont écrits dans status/2.
%
% Elle ne répond qu'au noeud de base file(Chemin) (chemin absolu), jamais à un
% simple atome. Les états mesurables (exists, is_dir, is_file, readable,
% writable, listed, read) sont définis à UN seul endroit : la table fsProbes de fsprobe.go.
% fs_probe/3 est le prédicat natif Go ; il échoue pour un état qu'il ne
% connaît pas, et la condition retombe alors sur les faits enregistrés.
% Pas de gestion des droits d'accès pour le moment (voir fsprobe.go).

provider(file(Path), State, V) :- fs_probe(State, Path, V).

% Le listing d'un répertoire (listed) et le contenu d'un fichier (read)
% divulguent du contenu : soumis au filtre may_reveal/2 du noyau (une action
% déclarée qui cause cet état doit être réalisable).
reveal_gate(file(_), listed).
reveal_gate(file(_), read).
