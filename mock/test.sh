#!/bin/bash
# end-to-end: sign in twice, copy under chaos (interrupted once), compare both libraries
cd "$(dirname "$0")/.."; export XDG_CONFIG_HOME=/tmp/stcfg; rm -rf $XDG_CONFIG_HOME
X="-X main.apiBase=http://127.0.0.1:9911/v1 -X main.authBase=http://127.0.0.1:9911 -X main.stepS=${STEP:-15}"
go build -o /tmp/mock ./mock && go build -race -ldflags "$X" -o /tmp/app . || exit 1
/tmp/mock > /tmp/mock.log & M=$!; /tmp/app > /tmp/app.log 2>&1 & P=$!; sleep 1.5
c(){ curl --noproxy 127.0.0.1 -s -H 'X-Transfer: 1' -d "{\"v\":\"$2\"}" 127.0.0.1:47831/api/$1; }
s(){ curl --noproxy 127.0.0.1 -s -H 'X-Transfer: 1' "127.0.0.1:47831/api/state?rows=${2:--1}" | python3 -c "import json,sys;S=json.load(sys.stdin);print($1)"; }
idle(){ for i in $(seq 400); do [ "$(s "S['busy'] or bool(S['src']['scan'] or S['dst']['scan'])")" = False ] && return; sleep .5; done; echo TIMEOUT; }
c client 0123456789abcdef0123456789abcdef; c login src; sleep 3; idle; c login dst; sleep 3; idle
s "S['src'],S['dst'],S['pct'],S['left']"
[ -n "$PREP" ] && { echo prepared $M $P; exit; }
c start; sleep 6; c stop; sleep 1; idle; s "'after stop:',S['ended'],round(S['pct'])"
kill $P; sleep .5; /tmp/app >> /tmp/app.log 2>&1 & P=$!; sleep 2; idle
s "'after restart:',S['src']['name'],S['dst']['name'],round(S['pct'])"
c start; sleep 1; idle; s "S['ended'],S['error'],S['note'],S['pct'],S['cats']"
s "'\n'.join(S['logs'][-40:])"
curl --noproxy 127.0.0.1 -s 127.0.0.1:9911/dump > /tmp/dump1.json
c start; sleep 1; idle; s "'second run:',S['ended'],[ (r['name'],r['status']) for r in S['rows'] if r['status']!='have']"
curl --noproxy 127.0.0.1 -s 127.0.0.1:9911/dump > /tmp/dump2.json
kill $P $M; cat /tmp/mock.log; grep -A20 "DATA RACE" /tmp/app.log | head -60
python3 - <<'PY'
import json
a,b=[json.load(open(f'/tmp/dump{i}.json')) for i in (1,2)]
o,n=a['old'],a['new']
for k,v in o['lib'].items():
    w=n['lib'][k]; miss=[x for x in v if x not in w]
    pre={'spotify:track:tr0000','spotify:track:tr0001','spotify:track:tr0002'} if k=='tracks' else set()
    A=[x for x in v if x in w and x not in pre]; B=[x for x in w if x not in pre]
    print(k,len(v),'missing',miss,'same order',A==B)
L=[p for p in n['lists']]
print('order',[p['Name'] for p in L]==[p['Name'] for p in o['lists'] if p['Owner']!='spotify']+['already here'],len(L))
for p in o['lists']:
    q=[x for x in L if x['Name']==p['Name']]
    want=[i for i in (p['Items'] or []) if i not in('local','null')]
    if p['Owner']=='old' and (len(q)!=1 or (q[0]['Items'] or [])!=want or q[0]['Public']!=p['Public'] or q[0]['Desc']!="it's mine"): print('BAD',p['Name'],len(q),len(want),[len(x['Items'] or []) for x in q])
print('cover',[p['Uploaded'] for p in L if p['Uploaded']],'rerun unchanged',a['new']==b['new'],'calls',a['calls'],b['calls'])
PY
