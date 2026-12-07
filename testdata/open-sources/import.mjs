/* Run from any directory with Node 22+. During tests only the compact snapshots are read.
   Data: OpenLigaDB (ODbL) and Hudl StatsBomb Open Data, World Cup 2022.
   https://www.openligadb.de/lizenz  https://github.com/hudl/open-data */
import {readFile, writeFile} from 'node:fs/promises';
import {join} from 'node:path';
const sb = 'https://raw.githubusercontent.com/hudl/open-data/master/data';
async function source(url, localName) {
  if (process.env.SCORETRACK_DOWNLOAD_DIR) {
    return JSON.parse(await readFile(join(process.env.SCORETRACK_DOWNLOAD_DIR, localName), 'utf8'));
  }
  const response = await fetch(url);
  if (!response.ok) throw Error(url + ' returned ' + response.status);
  return response.json();
}
const round = await source('https://api.openligadb.de/getmatchdata/bl1/2024/1', 'scoretrack-openliga-round.json');
const matches = await source(sb + '/matches/43/106.json', 'scoretrack-sb-matches.json');
const events = await source(sb + '/events/3869151.json', 'scoretrack-sb-events.json');
const records = [];
function record(source, id, leagueId, league, utc, teams, general, content) {
  const time = new Intl.DateTimeFormat('en-GB', {timeZone:'Asia/Bangkok',hour:'2-digit',minute:'2-digit'}).format(new Date(utc));
  const status = {started:true, finished:true, short:'FT', liveTime:'FT', utcTime:utc,
    scoreStr:teams.map(t=>t.score).join(' - '), startTimeStr:time, leagueId, leagueName:league};
  records.push({source, match:{match_id:id, league_id:leagueId, league, status:'FT', match_time:utc, time,
    home_team:teams[0], away_team:teams[1]}, detail:{data_source:source, general:{...general,
    leagueId, leagueName:league, matchTimeUTC:utc}, header:{teams,status},content}});
}
for (const m of round) {
  const final = m.matchResults.find(r=>r.resultTypeID===2);
  if (!m.matchIsFinished || !final) throw Error('Expected completed historical round');
  const teams = [m.team1,m.team2].map((t,i)=>({id:t.teamId,name:t.teamName,score:i?final.pointsTeam2:final.pointsTeam1}));
  const goals = m.goals.map(g=>({time:String(g.matchMinute),type:'goal',isHome:g.scoringTeamId===m.team1.teamId,
    player:g.goalGetterName,score:g.scoreTeam1+' - '+g.scoreTeam2}));
  record('openligadb',m.matchID,m.leagueId,m.leagueName,m.matchDateTimeUTC,teams,
    {venue:m.location?.locationStadium,round:m.group.groupName},{matchFacts:{events:{events:goals}}});
}
const m = matches.find(m=>m.match_id===3869151);
const teams = [m.home_team,m.away_team].map((team,i)=>{
  const side = i?'away':'home';
  return {id:team[side+'_team_id'],name:team[side+'_team_name'],score:m[side+'_score']};
});
const lineup = {};
const timeline = [];
const shots = [0,0], score = [0,0];
for (const e of events) {
  const home = e.team.id===teams[0].id;
  const item = {time:String(e.minute),isHome:home,player:e.player?.name};
  if (e.type.name==='Starting XI') {
    lineup[home?'homeTeam':'awayTeam'] = {formation:String(e.tactics.formation).split('').join('-'),
      players:e.tactics.lineup.map(p=>({name:p.player.name,shirtNumber:p.jersey_number,role:p.position.name}))};
  }
  if (e.shot) shots[home?0:1]++;
  if (e.shot?.outcome.name==='Goal' || e.type.name==='Own Goal Against') {
    if (e.type.name==='Own Goal Against') item.isHome=!home;
    score[item.isHome?0:1]++;
    timeline.push({...item,type:'goal',score:score.join(' - ')});
  } else if (e.substitution) {
    timeline.push({...item,type:'sub',subOut:e.player.name,subIn:e.substitution.replacement.name});
  } else {
    const card = e.foul_committed?.card || e.bad_behaviour?.card;
    if (card) timeline.push({...item,type:'card',card:card.name==='Yellow Card'?'yellow':'red'});
  }
}
if (score[0]!==m.home_score || score[1]!==m.away_score || records.length!==9) throw Error('Source totals changed');
record('statsbomb',m.match_id,m.competition.competition_id,m.competition.competition_name,
  new Date(m.match_date+'T'+m.kick_off+'+03:00').toISOString(),teams,
  {venue:m.stadium.name,referee:m.referee.name,round:m.competition_stage.name},
  {lineup,matchFacts:{events:{events:timeline}},stats:{Periods:{All:{stats:[{stats:[{title:'Total Shots',stats:shots}]}]}}}});
await writeFile(new URL('./sample.json',import.meta.url), JSON.stringify(records,null,2)+'\n');
