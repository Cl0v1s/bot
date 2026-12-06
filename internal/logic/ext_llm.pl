% Extension « demandé au LLM » : repli pour tout fait INCONNU qu'aucune autre
% extension ne sait mesurer. Prolog ne devine rien : il demande au LLM, qui
% peut faire des appels d'outils pour observer le monde, et dont la réponse
% (true / false / unknown) est écrite dans status/2 par le noyau (refresh).
% llm_probe/3 est un prédicat natif Go (llm.go) ; sans demandeur configuré, il
% échoue et le fait reste inconnu.
%
% Ne pose la question que si le fait n'est pas déjà connu (vrai ou faux) : une
% réponse est conservée tant qu'un effet d'action ou un nouveau fait ne la
% remplace pas. Chargée après ext_fs.pl : les états mesurés par le disque
% passent toujours en premier.

provider(E, S, V) :- \+ status(E, S), \+ not_status(E, S), llm_probe(E, S, V).
